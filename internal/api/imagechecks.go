package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/store"
)

// nodeImagesLimit is how long a node's answer about its images is waited for:
// a busy Pi's Podman takes seconds to list them.
const nodeImagesLimit = 20 * time.Second

// Check finds which containers have a newer image, as public.proto states.
func (s imagesService) Check(ctx context.Context, _ *pb.ImagesServiceCheckRequest) (*pb.ImagesServiceCheckResponse, error) {
	checks, err := s.updates.check(ctx)
	if err != nil {
		return nil, err
	}
	return &pb.ImagesServiceCheckResponse{Checks: checks}, nil
}

// answer is what one read gave: a value, or why there is none.
type answer[V any] struct {
	value V
	err   error
}

// readEach reads each of keys, once, all at once, and returns every answer.
func readEach[K comparable, V any](ctx context.Context, keys []K, read func(context.Context, K) (V, error)) map[K]answer[V] {
	answers := map[K]answer[V]{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	once := map[K]bool{}
	for _, k := range keys {
		if once[k] {
			continue
		}
		once[k] = true
		wg.Go(func() {
			v, err := read(ctx, k)
			mu.Lock()
			defer mu.Unlock()
			answers[k] = answer[V]{v, err}
		})
	}
	wg.Wait()
	return answers
}

// nodeDigests asks n for the digests of its containers' images, for
// nodeImagesLimit.
func (u *ImageUpdates) nodeDigests(ctx context.Context, n copyNode) (map[string][]string, error) {
	ctx, cancel := context.WithTimeout(ctx, nodeImagesLimit)
	defer cancel()
	return u.Digests(ctx, n.id)
}

// imageAt is the image of a digest, in the repository of image, a canonical
// reference.
type imageAt struct{ image, digest string }

// versionAt reads the version of the image at a digest, once ever: a digest's
// version never changes, so it is cached by repository@digest and read again
// for no later check. A failed read is not cached: the next check tries it
// again. Without this, every open of the Images tab would read the version of
// each old and new image, which counts against the registry's anonymous pull
// limit, and against the nodes' real downloads once the scheduler checks daily.
func (u *ImageUpdates) versionAt(ctx context.Context, i imageAt) (string, error) {
	ref, err := registry.WithDigest(i.image, i.digest)
	if err != nil {
		return "", err
	}
	u.versionsMu.Lock()
	version, cached := u.versions[ref]
	u.versionsMu.Unlock()
	if cached {
		return version, nil
	}
	version, err = u.Registry.Version(ctx, ref)
	if err != nil {
		return "", err
	}
	u.versionsMu.Lock()
	if u.versions == nil {
		u.versions = map[string]string{}
	}
	u.versions[ref] = version
	u.versionsMu.Unlock()
	return version, nil
}

// check finds which containers have a newer image, as ImagesService.Check
// states, and stores what it found, with the containers whose image is still
// the one it looked at, in one write. It needs no caller. It asks every
// registry and every node at once, and each once for one image, however the
// files write it. A node that doesn't lead finds and stores nothing.
func (u *ImageUpdates) check(ctx context.Context) ([]*pb.ImageCheck, error) {
	if err := u.Node.CheckLeading(); err != nil {
		return nil, err
	}
	ws, err := records.Workloads(u.Node.Store())
	if err != nil {
		return nil, err
	}
	assigned, err := u.assigned()
	if err != nil {
		return nil, err
	}
	refs := map[string]string{} // the canonical reference of each file's image, by container
	var tags []string
	var nodes []copyNode
	for _, w := range ws {
		if _, fixed := registry.DigestIn(w.Image); fixed {
			continue
		}
		if refs[w.Name], err = registry.Canonical(w.Image); err != nil {
			return nil, fmt.Errorf("api: the container %s: %w", w.Name, err)
		}
		tags = append(tags, refs[w.Name])
		nodes = append(nodes, assigned[w.Name]...)
	}
	var onNodes map[copyNode]answer[map[string][]string]
	var wg sync.WaitGroup
	wg.Go(func() { onNodes = readEach(ctx, nodes, u.nodeDigests) })
	newest := readEach(ctx, tags, u.Registry.Digest)
	wg.Wait()

	found := make([]finding, len(ws))
	var versions []imageAt // the images whose version is to be read
	for i, w := range ws {
		var copies []copyAnswer
		for _, n := range assigned[w.Name] {
			on := onNodes[n]
			digests, there := on.value[w.Name]
			copies = append(copies, copyAnswer{node: n.name, digests: digests, there: there, err: on.err})
		}
		f := judge(w, newest[refs[w.Name]], copies)
		if f.state == pb.ImageCheck_STATE_UPDATE_AVAILABLE {
			versions = append(versions, imageAt{refs[w.Name], f.runs}, imageAt{refs[w.Name], f.newest})
		}
		found[i] = f
	}
	version := readEach(ctx, versions, u.versionAt)
	if err := ctx.Err(); err != nil {
		// What the reads cut short say is of the caller, and of no image.
		return nil, connect.NewError(connect.CodeCanceled, "the check was stopped").WithCause(err)
	}

	at := timestamppb.New(u.Node.Clock().Now())
	checks := make([]*pb.ImageCheck, len(ws))
	for i, w := range ws {
		f := found[i]
		c := &pb.ImageCheck{Container: w.Name, Image: w.Image, State: f.state, Error: records.Text(f.reason), CheckedAt: at}
		if f.state == pb.ImageCheck_STATE_UPDATE_AVAILABLE {
			was, is := version[imageAt{refs[w.Name], f.runs}], version[imageAt{refs[w.Name], f.newest}]
			c.Version, c.NewVersion = records.Text(was.value), records.Text(is.value)
			for _, v := range []answer[string]{was, is} {
				if v.err != nil {
					c.Error = records.Text("a version: " + words(v.err))
				}
			}
		}
		checks[i] = c
	}
	_, err = u.Node.WriteRecords(func(st *store.Store) ([]store.Record, error) {
		var recs []store.Record
		for i, w := range ws {
			now, err := same(st, w)
			if errors.Is(err, errReplaced) || err == nil && now.RunImage() != w.RunImage() {
				continue
			}
			if err != nil {
				return nil, err
			}
			state, err := records.ImageStateOf(st, now)
			if err != nil {
				return nil, err
			}
			state.Rec.Check, state.Rec.Newest = checks[i], newest[refs[w.Name]].value
			rec, err := state.Record()
			if err != nil {
				return nil, err
			}
			recs = append(recs, rec)
		}
		return recs, nil
	})
	if err != nil {
		return nil, err
	}
	return checks, nil
}

// copyAnswer is what a node a container is assigned to says of its copy.
type copyAnswer struct {
	node    string
	digests []string // of the image the copy was made from
	there   bool     // the node has a copy
	err     error    // the node didn't answer
}

// finding is what a check finds of a container.
type finding struct {
	state  pb.ImageCheck_State
	reason string // with UNKNOWN
	// With UPDATE_AVAILABLE, the digest of the image the container runs, and
	// of the one its tag names.
	runs, newest string
}

// judge says how w stands, newest being the digest its file's tag names now,
// and copies its copies on the connected nodes it is assigned to. A container
// that an update pinned runs what it is pinned to, on a node that is away too;
// any other runs what each node says it does.
func judge(w records.Workload, newest answer[string], copies []copyAnswer) finding {
	unknown := func(reason string) finding {
		return finding{state: pb.ImageCheck_STATE_UNKNOWN, reason: reason}
	}
	updateAvailable := func(runs string) finding {
		return finding{state: pb.ImageCheck_STATE_UPDATE_AVAILABLE, runs: runs, newest: newest.value}
	}
	if _, fixed := registry.DigestIn(w.Image); fixed {
		return finding{state: pb.ImageCheck_STATE_FIXED}
	}
	if newest.err != nil {
		return unknown(words(newest.err))
	}
	now, pinned := pinnedTo(w)
	if pinned && now != newest.value {
		return updateAvailable(now)
	}
	answered := false
	var silent, unnamed *copyAnswer // the first copy whose node didn't answer, and whose image has no digest
	for _, c := range copies {
		switch {
		case c.err != nil:
			silent = cmp.Or(silent, &c)
		case !c.there:
		case slices.Contains(c.digests, newest.value):
			answered = true
		case pinned:
			// It has yet to restart with the image, or can't: an update would
			// change nothing.
			return unknown(c.node + " still runs the old image")
		case len(c.digests) == 0:
			unnamed = cmp.Or(unnamed, &c)
		default:
			return updateAvailable(c.digests[0])
		}
	}
	switch {
	case unnamed != nil:
		return unknown(unnamed.node + ": its image has no digest")
	case answered, pinned:
		return finding{state: pb.ImageCheck_STATE_CURRENT}
	case silent != nil:
		return unknown(silent.node + ": " + words(silent.err))
	}
	return unknown("not running on a connected node")
}
