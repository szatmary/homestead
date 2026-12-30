package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/store"
)

// ImageReader reads what an image is from its registry, as registry.Client
// does.
type ImageReader interface {
	Digest(ctx context.Context, image string) (string, error)
	Version(ctx context.Context, image string) (string, error)
	Platforms(ctx context.Context, image string) ([]registry.Platform, error)
}

// ImageUpdates runs the changes of the containers' images, UpdateImage's and
// GoBack's, and the checks for newer ones (imagechecks.go), on the node that
// leads. How each stands is in the container's image-state record, which every
// node that holds the store shows. The node runs Run beside the API, which
// ImagesService and WorkloadsService share one with.
type ImageUpdates struct {
	Node Node
	// Registry reads what a container's image is from its registry, whichever
	// it is; Digests has node say, by container, the digests of the image each
	// of its containers was made from; and Pull has node download image,
	// however long that takes, unless it has it. Their errors are in words for
	// the caller.
	Registry ImageReader
	Digests  func(ctx context.Context, node uuid.UUID) (map[string][]string, error)
	Pull     func(ctx context.Context, node uuid.UUID, image string) error
	Errors   Errors
	Log      *slog.Logger

	mu       sync.Mutex
	underWay map[fileImage]bool // what this node changes the image of now

	versionsMu sync.Mutex
	versions   map[string]string // the version of each repository@digest, read once
}

// fileImage is a container, by its name and its creation, with the image its
// file names: a change of its image is of all three, and ends once the
// container's are others.
type fileImage struct {
	name    string
	created int64 // in nanoseconds
	image   string
}

func fileImageOf(w records.Workload) fileImage {
	return fileImage{name: w.Name, created: w.Created.UnixNano(), image: w.Image}
}

// errReplaced ends a change of a container's image.
var errReplaced = errors.New("the container was removed, or its file names another image")

// errImageChanged refuses a change whose container's running image moved
// between its start and the write that begins it, as a concurrent change
// finishing would: the image chosen was chosen from the old one.
var errImageChanged = errors.New("the container's image changed as this began; try again")

// same returns the container w as st holds it now, if it is still the one it
// was, and its file still names w's image; errReplaced otherwise.
func same(st *store.Store, w records.Workload) (records.Workload, error) {
	now, ok, err := records.WorkloadNamed(st, w.Name)
	if err != nil {
		return records.Workload{}, err
	}
	if !ok || fileImageOf(now) != fileImageOf(w) {
		return records.Workload{}, errReplaced
	}
	return now, nil
}

// UpdateImage has the container run the image its file's tag names now, as
// public.proto states.
func (s workloadsService) UpdateImage(ctx context.Context, req *pb.WorkloadsServiceUpdateImageRequest) (*pb.WorkloadsServiceUpdateImageResponse, error) {
	image, err := s.updates.begin(ctx, req.GetName(), s.updates.newest)
	if err != nil {
		return nil, err
	}
	return &pb.WorkloadsServiceUpdateImageResponse{Image: image}, nil
}

// GoBack has the container run the image it ran before, as public.proto
// states.
func (s workloadsService) GoBack(ctx context.Context, req *pb.WorkloadsServiceGoBackRequest) (*pb.WorkloadsServiceGoBackResponse, error) {
	image, err := s.updates.begin(ctx, req.GetName(), before)
	if err != nil {
		return nil, err
	}
	return &pb.WorkloadsServiceGoBackResponse{Image: image}, nil
}

// chosenImage is the image a change has a container run.
type chosenImage struct {
	pin *pb.ImagePin
	// newest is when the registry said that the file's tag names it; zero if
	// it wasn't asked.
	newest time.Time
}

// begin begins a change of the image of the container name, to the one that
// choose picks, and returns that image. The change runs on by itself (change),
// as long as this node leads, whatever becomes of ctx.
func (u *ImageUpdates) begin(ctx context.Context, name string, choose func(context.Context, records.Workload) (chosenImage, error)) (image string, err error) {
	w, ok, err := records.WorkloadNamed(u.Node.Store(), name)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", noContainer(name)
	}
	if !u.reserve(w) {
		return "", connect.NewError(connect.CodeFailedPrecondition, "updating")
	}
	defer func() {
		if err != nil {
			u.release(w)
		}
	}()
	to, err := choose(ctx, w)
	if err != nil {
		return "", err
	}
	if image, err = registry.WithDigest(w.Image, to.pin.GetDigest()); err != nil {
		return "", err
	}
	err = u.write(w, func(now records.Workload, state *pb.ImageStateRecord) (*pb.ImagePin, error) {
		// A change that finished between the read above and here moved the pin,
		// and the one chosen was chosen from the old one: refuse, as a check
		// does, rather than take the container back to where it no longer is.
		if now.RunImage() != w.RunImage() {
			return nil, errImageChanged
		}
		state.Change, state.Downloads = &pb.ImageChange{State: pb.ImageChange_STATE_DOWNLOADING}, image
		return nil, nil
	})
	if errors.Is(err, errReplaced) {
		return "", connect.NewError(connect.CodeAborted, errReplaced.Error())
	}
	if errors.Is(err, errImageChanged) {
		return "", connect.NewError(connect.CodeAborted, errImageChanged.Error())
	}
	if err != nil {
		return "", err
	}
	if err := u.Node.WhileLeading(func(ctx context.Context) {
		defer u.release(w)
		u.change(ctx, w, to, image)
	}); err != nil {
		return "", err
	}
	return image, nil
}

// reserve takes w, with the image its file names, for one change, until
// release; false if another has it.
func (u *ImageUpdates) reserve(w records.Workload) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.underWay[fileImageOf(w)] {
		return false
	}
	if u.underWay == nil {
		u.underWay = map[fileImage]bool{}
	}
	u.underWay[fileImageOf(w)] = true
	return true
}

func (u *ImageUpdates) release(w records.Workload) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.underWay, fileImageOf(w))
}

func (u *ImageUpdates) changing(w records.Workload) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.underWay[fileImageOf(w)]
}

// write makes edit to the image-state record of w, in one write under the
// node's write lock, if w is still the same (same), and errReplaced otherwise.
// edit is given w as it is now, and returns the pin the same write gives it;
// nil leaves the one it has.
func (u *ImageUpdates) write(w records.Workload, edit func(now records.Workload, state *pb.ImageStateRecord) (*pb.ImagePin, error)) error {
	_, err := u.Node.WriteRecords(func(st *store.Store) ([]store.Record, error) {
		now, err := same(st, w)
		if err != nil {
			return nil, err
		}
		state, err := records.ImageStateOf(st, now)
		if err != nil {
			return nil, err
		}
		pin, err := edit(now, state.Rec)
		if err != nil {
			return nil, err
		}
		rec, err := state.Record()
		if err != nil || pin == nil {
			return []store.Record{rec}, err
		}
		value, err := now.WithRun(func(rec *pb.WorkloadRecord) error {
			rec.Pin = pin
			return nil
		})
		if err != nil || value == nil {
			return []store.Record{rec}, err
		}
		// The pin comes first: a node that takes the records in turn never has
		// the change ended, and no pin.
		return []store.Record{{Key: records.WorkloadKey(now.Name), Value: value}, rec}, nil
	})
	return err
}

// before is the pin that takes w back to the image it ran before, from which
// it can go back to the one it runs now.
func before(_ context.Context, w records.Workload) (chosenImage, error) {
	previous, ok := registry.DigestIn(w.PreviousImage())
	if !ok {
		return chosenImage{}, connect.NewError(connect.CodeFailedPrecondition, "nothing to go back to")
	}
	now, _ := registry.DigestIn(w.RunImage())
	return chosenImage{pin: &pb.ImagePin{Image: w.Image, Digest: previous, Previous: now}}, nil
}

// newest is the pin that has w run what its file's tag names now. The image it
// can go back to is the one it is pinned to; or, before its first update, the
// one a connected node runs, none if it runs on none.
func (u *ImageUpdates) newest(ctx context.Context, w records.Workload) (chosenImage, error) {
	if _, fixed := registry.DigestIn(w.Image); fixed {
		return chosenImage{}, connect.NewError(connect.CodeFailedPrecondition, "its file names a digest")
	}
	read := u.Node.Clock().Now()
	digest, err := u.Registry.Digest(ctx, w.Image)
	if err != nil {
		return chosenImage{}, unreachable(err)
	}
	to := chosenImage{pin: &pb.ImagePin{Image: w.Image, Digest: digest}, newest: read}
	if now, pinned := pinnedTo(w); pinned {
		if now == digest {
			return chosenImage{}, errUpToDate
		}
		to.pin.Previous = now
		return to, nil
	}
	copies, err := u.copies(ctx, w.Name)
	if err != nil {
		return chosenImage{}, err
	}
	behind := slices.IndexFunc(copies, func(digests []string) bool { return !slices.Contains(digests, digest) })
	switch {
	case behind < 0 && len(copies) > 0:
		return chosenImage{}, errUpToDate
	case behind >= 0 && len(copies[behind]) > 0:
		if to.pin.Previous, err = u.wholeImage(ctx, w.Image, copies[behind]); err != nil {
			return chosenImage{}, err
		}
	}
	return to, nil
}

var errUpToDate = connect.NewError(connect.CodeFailedPrecondition, "up to date")

// pinnedTo returns the digest that an update pinned w to; ok is false if none
// did, or its file names another image since.
func pinnedTo(w records.Workload) (digest string, ok bool) {
	if w.RunImage() == w.Image {
		return "", false
	}
	return registry.DigestIn(w.RunImage())
}

// copies returns the digests of the image that each copy of the container name
// on a connected node was made from. A node that can't say which is an error.
func (u *ImageUpdates) copies(ctx context.Context, name string) ([][]string, error) {
	nodes, err := u.nodesOf(name)
	if err != nil {
		return nil, err
	}
	var copies [][]string
	read := readEach(ctx, nodes, u.nodeDigests)
	for _, n := range nodes {
		if err := read[n].err; err != nil {
			return nil, unreachable(fmt.Errorf("%s: %s", n.name, words(err)))
		}
		if digests, ok := read[n].value[name]; ok {
			copies = append(copies, digests)
		}
	}
	return copies, nil
}

// wholeImage returns which of digests, those one node gives of an image it
// has of image's repository, names the image for every platform it is built
// for: a node that pulled an index gives its digest, and that of its own
// platform's image, which no other type of node can run. If the registry has
// none of them any more, it is the first.
func (u *ImageUpdates) wholeImage(ctx context.Context, image string, digests []string) (string, error) {
	if len(digests) == 1 {
		return digests[0], nil
	}
	whole, most := digests[0], 0
	for _, d := range digests {
		ref, err := registry.WithDigest(image, d)
		if err != nil {
			return "", err
		}
		platforms, err := u.Registry.Platforms(ctx, ref)
		switch {
		case errors.Is(err, registry.ErrNotFound):
			continue
		case err != nil:
			return "", unreachable(err)
		}
		if len(platforms) > most {
			whole, most = d, len(platforms)
		}
	}
	return whole, nil
}

// change has the nodes of w download image, and then pins w to it, to's: the
// old image runs until then, and if a download fails, nothing changes. ctx
// ends as this node stops leading, which drops the change: the next leader
// says so (settle).
func (u *ImageUpdates) change(ctx context.Context, w records.Workload, to chosenImage, image string) {
	err := u.whileSame(ctx, w, func(ctx context.Context) error { return u.download(ctx, w.Name, image) })
	if err == nil {
		err = u.write(w, func(now records.Workload, state *pb.ImageStateRecord) (*pb.ImagePin, error) {
			state.Change, state.Downloads = nil, ""
			state.Check, state.Newest = checkOf(now, to, state)
			return to.pin, nil
		})
	}
	unchanged := func(level slog.Level, why error) {
		u.Log.Log(ctx, level, "a container's image didn't change", "container", w.Name, "image", image, "err", why)
	}
	switch {
	case err == nil:
		u.Log.Info("a container's image changed", "container", w.Name, "image", image)
	case ctx.Err() != nil, errors.Is(err, errReplaced), u.notLeading(err):
		unchanged(slog.LevelInfo, err)
	default:
		unchanged(slog.LevelWarn, err)
		reason := records.Text(words(err))
		if err := u.write(w, func(_ records.Workload, state *pb.ImageStateRecord) (*pb.ImagePin, error) {
			state.Change, state.Downloads = &pb.ImageChange{State: pb.ImageChange_STATE_FAILED, Error: reason}, ""
			return nil, nil
		}); err != nil && !errors.Is(err, errReplaced) && !u.notLeading(err) {
			u.Log.Error("why a container's image didn't change can't be stored", "container", w.Name, "err", err)
		}
	}
}

// notLeading reports whether err is a write's on a node that doesn't lead.
func (u *ImageUpdates) notLeading(err error) bool {
	return errors.Is(err, u.Errors.NotLeader) || errors.Is(err, u.Errors.NoLeader)
}

// checkOf returns the check of w, and the digest its tag names, once a change
// to to is made, state being its record until then. An update's makes it
// current, at the version that a check read of the same image; none is known
// after a GoBack, or if a check has found a newer image since the update
// began.
func checkOf(w records.Workload, to chosenImage, state *pb.ImageStateRecord) (check *pb.ImageCheck, newest string) {
	digest, was := to.pin.GetDigest(), state.GetCheck()
	switch {
	case to.newest.IsZero():
		return nil, ""
	case state.GetNewest() != "" && state.GetNewest() != digest && was.GetCheckedAt().AsTime().After(to.newest):
		return nil, ""
	}
	check = &pb.ImageCheck{Container: w.Name, Image: w.Image, State: pb.ImageCheck_STATE_CURRENT, CheckedAt: timestamppb.New(to.newest)}
	if state.GetNewest() == digest {
		check.Version = was.GetNewVersion()
	}
	return check, digest
}

// whileSame runs do, with a context that ends, by errReplaced, once w is
// removed, or its file names another image (same). Its error is why the
// context ended, if it did, and otherwise do's.
func (u *ImageUpdates) whileSame(ctx context.Context, w records.Workload, do func(context.Context) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	stored, unsubscribe := u.Node.Store().Subscribe()
	var watch sync.WaitGroup
	watch.Go(func() {
		for {
			if _, err := same(u.Node.Store(), w); err != nil {
				cancel(err)
				return
			}
			for changed := false; !changed; {
				select {
				case <-ctx.Done():
					return
				case r, ok := <-stored:
					if !ok {
						cancel(errStoreClosed)
						return
					}
					changed = r.Key == records.WorkloadKey(w.Name)
				}
			}
		}
	})
	err := do(ctx)
	if ended := context.Cause(ctx); ended != nil {
		err = ended
	}
	cancel(nil)
	watch.Wait()
	unsubscribe()
	return err
}

// Run keeps the image-state records true while this node leads (settle), until
// ctx ends. It settles when it comes to lead, when a container changes, and
// when a settle failed, to try again; never on a quiet tick, which is only how
// it finds it has come to lead. settle walks every state and container file: on
// a Pi Zero, doing that every membership.Interval for nothing would burn the
// node's memory and CPU floor.
func (u *ImageUpdates) Run(ctx context.Context) error {
	failures := failurelog.New[struct{}](u.Log, slog.LevelError, "")
	wake, stop := newWaiter(u.Node, map[store.Kind]bool{store.KindWorkload: true}, false)
	defer stop()
	settled := false // this node leads, and its states are kept
	changed := false // a container changed since the last settle
	for {
		switch {
		case !u.Node.IsLeader():
			settled = false
		case settled && !changed:
			// A quiet tick while already settled: nothing to walk.
		default:
			err := u.settle()
			settled = err == nil // a node that lost the lead settles again when it leads anew
			switch {
			case err == nil, u.notLeading(err):
				failures.Recovered(struct{}{}, "the states of the containers' images are kept again")
			default:
				failures.Failed(struct{}{}, "the states of the containers' images can't be kept", err)
			}
		}
		woken, stored, err := wake.wait(ctx)
		if !woken || err != nil {
			return err
		}
		changed = stored
	}
}

// settle deletes each image-state record that counts for no container, and has
// each change that this node doesn't make, one that an earlier leader or run
// left, be one that failed, "interrupted". It takes the write lock only for
// records there are to write.
func (u *ImageUpdates) settle() error {
	recs, err := u.unsettled(u.Node.Store())
	if err != nil || len(recs) == 0 {
		return err
	}
	_, err = u.Node.WriteRecords(u.unsettled)
	return err
}

// unsettled returns the records that settle writes over those in st.
func (u *ImageUpdates) unsettled(st *store.Store) ([]store.Record, error) {
	states, err := records.ImageStates(st)
	if err != nil || len(states) == 0 {
		return nil, err
	}
	ws, err := records.Workloads(st)
	if err != nil {
		return nil, err
	}
	var recs []store.Record
	for _, state := range states {
		i := slices.IndexFunc(ws, state.Of)
		switch {
		case i < 0:
			state.Rec.Change, state.Rec.Check = nil, nil
		case state.Rec.GetChange().GetState() == pb.ImageChange_STATE_DOWNLOADING && !u.changing(ws[i]):
			state.Rec.Change, state.Rec.Downloads = &pb.ImageChange{State: pb.ImageChange_STATE_FAILED, Error: "interrupted"}, ""
		default:
			continue
		}
		rec, err := state.Record()
		if err != nil {
			return nil, err
		}
		recs = append(recs, rec)
	}
	return recs, nil
}

// download has each connected node of the container name download image, all at
// once, and returns once all have it, those that the container comes to
// meanwhile too. The first download that fails ends the others, and its error
// names the node.
func (u *ImageUpdates) download(ctx context.Context, name, image string) error {
	has := map[copyNode]bool{}
	for {
		nodes, err := u.nodesOf(name)
		if err != nil {
			return err
		}
		nodes = slices.DeleteFunc(nodes, func(n copyNode) bool { return has[n] })
		if len(nodes) == 0 {
			return nil
		}
		if err := u.pullOnEach(ctx, nodes, image); err != nil {
			return err
		}
		for _, n := range nodes {
			has[n] = true
		}
	}
}

func (u *ImageUpdates) pullOnEach(ctx context.Context, nodes []copyNode, image string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	for _, n := range nodes {
		wg.Go(func() {
			if err := u.Pull(ctx, n.id, image); err != nil {
				cancel(fmt.Errorf("%s: %s", n.name, words(err)))
			}
		})
	}
	wg.Wait()
	return context.Cause(ctx)
}

// copyNode is a node a container is assigned to.
type copyNode struct {
	id   uuid.UUID
	name string
}

// nodesOf returns the connected nodes that the container name is assigned to,
// sorted by name.
func (u *ImageUpdates) nodesOf(name string) ([]copyNode, error) {
	all, err := u.assigned()
	return all[name], err
}

// assigned returns the connected nodes that each container is assigned to,
// sorted by name, by the container's name.
func (u *ImageUpdates) assigned() (map[string][]copyNode, error) {
	nodes, err := connectedNodes(u.Node)
	if err != nil {
		return nil, err
	}
	assignments, err := records.Assignments(u.Node.Store())
	if err != nil {
		return nil, err
	}
	of := map[string][]copyNode{}
	for _, a := range assignments {
		for _, n := range nodes {
			if slices.Contains(a.Nodes, n.id) {
				of[a.Name] = append(of[a.Name], n)
			}
		}
	}
	return of, nil
}

// connectedNodes returns the approved nodes that are connected to node, itself
// among them, sorted by name.
func connectedNodes(node Node) ([]copyNode, error) {
	all, err := records.Nodes(node.Store())
	if err != nil {
		return nil, err
	}
	up := map[string]bool{node.ID().String(): true}
	for _, p := range node.Table().Connected() {
		up[p.From.String()] = true
	}
	var nodes []copyNode
	for _, n := range all {
		if n.GetState() != pb.NodeState_NODE_STATE_APPROVED || !up[n.GetId()] {
			continue
		}
		id, err := uuid.Parse(n.GetId())
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, copyNode{id: id, name: n.GetName()})
	}
	slices.SortFunc(nodes, func(a, b copyNode) int { return nodeOrder(a.name, a.id.String(), b.name, b.id.String()) })
	return nodes, nil
}
