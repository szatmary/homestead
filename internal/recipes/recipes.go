// Package recipes builds the images of recipes, git repositories, as the
// leader queues them: a commit is built for each CPU type, and the registry is
// given one index of those images under one tag.
package recipes

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
)

// maxLog is the most bytes kept of a build's output, its last.
const maxLog = 1 << 20

// Repository is the recipes' repositories, and the record of each one's last
// build.
type Repository interface {
	// Resolve returns the commit that ref, a full ref name or a commit's
	// hash, names, and the platforms the commit limits its build to; none
	// for every CPU type of Arches.
	Resolve(ctx context.Context, name, ref string) (commit string, platforms []string, err error)
	// Fetch brings a recipe from elsewhere up to date; it does nothing to a
	// hosted one.
	Fetch(ctx context.Context, name string) error
	// Archive returns the commit's tree as a tar archive.
	Archive(ctx context.Context, name, commit string) (io.ReadCloser, error)
	// Save keeps build as the recipe's last, with its log.
	Save(ctx context.Context, name string, build *pb.RecipeBuild, log []byte) error
}

// Config is what Builds builds with.
type Config struct {
	Repos Repository
	// Arches returns the CPU types to build for; none if no machine builds.
	Arches func() ([]string, error)
	// Build builds src, a tar archive, for platform on a build machine, puts
	// the image in the registry under repo and tag, and returns its digest.
	// Which machine builds, and the build's output, goes to log.
	Build func(ctx context.Context, repo, tag, platform string, src io.ReadCloser, log io.Writer) (digest string, err error)
	// Registry reaches the cluster's registry at registry.ClusterHost, with
	// no login.
	Registry *http.Client
	Clock    clock.Clock
	Log      *slog.Logger // of the records that can't be saved
}

// Builds is the queue of recipe builds: each recipe's run one at a time, in
// the order queued.
type Builds struct {
	ctx context.Context
	c   Config

	mu     sync.Mutex
	queues map[string][]*Build // by recipe: the first of each is running
	wg     sync.WaitGroup
}

// New returns a queue whose builds run until ctx ends, as the node stops
// leading: each running then is interrupted, and each waiting dropped.
func New(ctx context.Context, c Config) *Builds {
	return &Builds{ctx: ctx, c: c, queues: map[string][]*Build{}}
}

// Wait returns once no build runs. No build may be queued after ctx ended.
func (b *Builds) Wait() { b.wg.Wait() }

// Queue queues a build of commit of the recipe name, which ref,
// refs/heads/main or a tag, named. With no commit the recipe is fetched as
// the build starts, and the commit ref names then is built.
func (b *Builds) Queue(name, ref, commit string) *Build {
	build := &Build{
		record:  &pb.RecipeBuild{Commit: commit, Ref: ref, State: pb.RecipeBuild_STATE_RUNNING, Queued: timestamppb.New(b.c.Clock.Now())},
		changed: make(chan struct{}),
	}
	build.ctx, build.cancel = context.WithCancel(b.ctx)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.queues[name] = append(b.queues[name], build)
	if len(b.queues[name]) == 1 {
		b.wg.Go(func() { b.drain(name) })
	}
	return build
}

// Current returns the recipe's build that runs now.
func (b *Builds) Current(name string) (*Build, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.queues[name]) == 0 {
		return nil, false
	}
	return b.queues[name][0], true
}

// cancelled is why a build that Cancel ended failed.
const cancelled = "cancelled"

// Cancel ends the recipe's build that runs, and those queued after it, and
// returns once each has ended, or ctx has. ok is false if there were none.
func (b *Builds) Cancel(ctx context.Context, name string) (ok bool, err error) {
	b.mu.Lock()
	queue := slices.Clone(b.queues[name])
	// The last first, so that none starts as the one before it ends.
	for _, build := range slices.Backward(queue) {
		build.cancel()
	}
	b.mu.Unlock()
	for _, build := range queue {
		if _, err := build.Follow(ctx, io.Discard); err != nil {
			return true, err
		}
	}
	return len(queue) > 0, nil
}

// drain runs the builds of the recipe name until none waits. There is one
// drain of a recipe while it has a queue (Queue).
func (b *Builds) drain(name string) {
	for build, ok := b.Current(name); ok; {
		switch {
		case b.ctx.Err() != nil:
			build.finish(pb.RecipeBuild_STATE_INTERRUPTED, "", nil)
		case build.ctx.Err() != nil:
			// Cancelled as it waited: the record kept is the one before.
			build.finish(pb.RecipeBuild_STATE_FAILED, cancelled, timestamppb.New(b.c.Clock.Now()))
		default:
			b.run(name, build)
		}
		ended := build
		build, ok = b.next(name)
		// Its followers hear of its end once it is the current one no more.
		ended.end()
	}
}

// next drops the recipe's build that ran, and returns the one after it. It
// is one step, so that a Queue either joins the queue this drain runs, or
// finds none and starts another.
func (b *Builds) next(name string) (*Build, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	queue := slices.Delete(b.queues[name], 0, 1)
	if len(queue) == 0 {
		delete(b.queues, name)
		return nil, false
	}
	b.queues[name] = queue
	return queue[0], true
}

// run runs one build, and saves it as it starts and as it ends. One cut
// short as ctx ends is not saved: the node no longer leads, and its record,
// left running, is no other's to overwrite.
func (b *Builds) run(name string, build *Build) {
	build.update(func(r *pb.RecipeBuild) { r.Started = timestamppb.New(b.c.Clock.Now()) })
	var err error
	if build.Record().GetCommit() == "" {
		// The fetch may take long: the record says it runs meanwhile.
		b.save(name, build)
		err = b.fetch(name, build)
	}
	var tag string
	var platforms []string
	if err == nil {
		tag, platforms, err = b.plan(build.ctx, name, build.Record())
	}
	build.update(func(r *pb.RecipeBuild) { r.Tag, r.Platforms = tag, platforms })
	b.save(name, build)
	if err == nil {
		err = b.build(name, tag, platforms, build)
	}
	now := timestamppb.New(b.c.Clock.Now())
	switch {
	case b.ctx.Err() != nil:
		build.finish(pb.RecipeBuild_STATE_INTERRUPTED, "", now)
		return
	case err != nil && build.ctx.Err() != nil:
		build.finish(pb.RecipeBuild_STATE_FAILED, cancelled, now)
	case err != nil:
		build.finish(pb.RecipeBuild_STATE_FAILED, reason(err), now)
	default:
		build.finish(pb.RecipeBuild_STATE_BUILT, "", now)
	}
	b.save(name, build)
}

// fetch fetches the recipe, and gives build the commit its ref names.
func (b *Builds) fetch(name string, build *Build) error {
	if err := b.c.Repos.Fetch(build.ctx, name); err != nil {
		return err
	}
	commit, _, err := b.c.Repos.Resolve(build.ctx, name, build.Record().GetRef())
	if err != nil {
		return err
	}
	build.update(func(r *pb.RecipeBuild) { r.Commit = commit })
	return nil
}

func (b *Builds) save(name string, build *Build) {
	record, log := build.snapshot()
	if err := b.c.Repos.Save(b.ctx, name, record, log); err != nil && b.ctx.Err() == nil {
		b.c.Log.Warn("recipes: a build's record couldn't be saved", "recipe", name, "commit", record.GetCommit(), "err", err)
	}
}

// Build is one build, queued, running or ended.
type Build struct {
	ctx    context.Context // of its work: cancel ends it
	cancel context.CancelFunc

	mu      sync.Mutex
	record  *pb.RecipeBuild
	log     []byte // the end of the output
	dropped int    // the bytes of output before log
	done    bool
	changed chan struct{} // closed, and replaced, as the build changes
}

// Write adds p to the build's output.
func (b *Build) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.log = append(b.log, p...)
	if over := len(b.log) - maxLog; over > 0 {
		b.log, b.dropped = b.log[over:], b.dropped+over
	}
	b.announce()
	return len(p), nil
}

// announce wakes the followers. b.mu must be held.
func (b *Build) announce() {
	close(b.changed)
	b.changed = make(chan struct{})
}

func (b *Build) update(change func(*pb.RecipeBuild)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	change(b.record)
	b.announce()
}

func (b *Build) finish(state pb.RecipeBuild_State, why string, at *timestamppb.Timestamp) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.record.State, b.record.Error, b.record.Finished = state, why, at
	b.announce()
}

// end says that nothing more comes of the build.
func (b *Build) end() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.done = true
	b.cancel()
	b.announce()
}

// Record returns the build as it stands.
func (b *Build) Record() *pb.RecipeBuild {
	record, _ := b.snapshot()
	return record
}

func (b *Build) snapshot() (*pb.RecipeBuild, []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return proto.Clone(b.record).(*pb.RecipeBuild), slices.Clone(b.log)
}

// Follow writes the build's output to out, from the first byte still kept,
// as it comes, and returns the build once it ended.
func (b *Build) Follow(ctx context.Context, out io.Writer) (*pb.RecipeBuild, error) {
	at := 0
	for {
		b.mu.Lock()
		at = max(at, b.dropped)
		next := slices.Clone(b.log[at-b.dropped:])
		done, changed := b.done, b.changed
		b.mu.Unlock()
		switch {
		case len(next) > 0:
			if _, err := out.Write(next); err != nil {
				return nil, fmt.Errorf("recipes: pass on a build's output: %w", err)
			}
			at += len(next)
		case done:
			return b.Record(), nil
		default:
			select {
			case <-changed:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
}
