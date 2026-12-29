package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
)

// ImageReader reads what an image is from its registry, as registry.Client
// does.
type ImageReader interface {
	Digest(ctx context.Context, image string) (string, error)
	Version(ctx context.Context, image string) (string, error)
	Platforms(ctx context.Context, image string) ([]registry.Platform, error)
}

// imageUpdates runs the changes of the containers' images, UpdateImage's and
// GoBack's, and the checks for newer ones (imagechecks.go), and holds what the
// leader alone knows of them, in memory. ImagesService and WorkloadsService
// share it.
type imageUpdates struct {
	node     Node
	registry ImageReader // Config.Images
	// digests and pull are Config.ImageDigests and Config.PullImage.
	digests func(ctx context.Context, node uuid.UUID) (map[string][]string, error)
	pull    func(ctx context.Context, node uuid.UUID, image string) error
	errs    Errors
	log     *slog.Logger

	mu sync.Mutex
	// underWay holds the containers whose image is being changed, by name,
	// each with the image its nodes download; "" until they begin to.
	underWay map[string]string
	failed   map[string]failedChange   // by container: its last change, if it failed
	checks   map[string]containerCheck // by container: what the last check found
}

// containerImage is what a failure and a check are of: a container, by its creation,
// with the image its file names and the one it runs. Each is shown only while
// the container's are these still.
type containerImage struct {
	created     int64 // in nanoseconds
	image, runs string
}

func imageNow(w records.Workload) containerImage {
	return containerImage{created: w.Created.UnixNano(), image: w.Image, runs: w.RunImage()}
}

type failedChange struct {
	of     containerImage
	reason string
}

type containerCheck struct {
	of    containerImage
	check *pb.ImageCheck
}

func newImageUpdates(cfg Config) *imageUpdates {
	return &imageUpdates{
		node: cfg.Node, registry: cfg.Images, digests: cfg.ImageDigests, pull: cfg.PullImage, errs: cfg.Errors, log: cfg.Log,
		underWay: map[string]string{}, failed: map[string]failedChange{}, checks: map[string]containerCheck{},
	}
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

// begin begins a change of the image of the container name, to the one that
// choose picks, and returns that image. The change runs on by itself (change),
// as long as this node leads, whatever becomes of ctx.
func (u *imageUpdates) begin(ctx context.Context, name string, choose func(context.Context, records.Workload) (*pb.ImagePin, error)) (image string, err error) {
	if !u.reserve(name) {
		return "", connect.NewError(connect.CodeFailedPrecondition, "updating")
	}
	defer func() {
		if err != nil {
			u.release(name)
		}
	}()
	w, ok, err := records.WorkloadNamed(u.node.Store(), name)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", noContainer(name)
	}
	pin, err := choose(ctx, w)
	if err != nil {
		return "", err
	}
	if image, err = registry.WithDigest(w.Image, pin.GetDigest()); err != nil {
		return "", err
	}
	u.downloading(name, image)
	if err := u.node.WhileLeading(func(ctx context.Context) {
		defer u.release(name)
		u.change(ctx, w, pin, image)
	}); err != nil {
		return "", err
	}
	return image, nil
}

// reserve takes the container name for one change of its image, until release;
// false if another has it.
func (u *imageUpdates) reserve(name string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, taken := u.underWay[name]; taken {
		return false
	}
	u.underWay[name] = ""
	return true
}

func (u *imageUpdates) release(name string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.underWay, name)
}

// downloading notes that the nodes download image for the container name, whose
// last change is no longer the one that failed.
func (u *imageUpdates) downloading(name, image string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.underWay[name] = image
	delete(u.failed, name)
}

// before is the pin that takes w back to the image it ran before, from which
// it can go back to the one it runs now.
func before(_ context.Context, w records.Workload) (*pb.ImagePin, error) {
	previous, ok := registry.DigestIn(w.PreviousImage())
	if !ok {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "nothing to go back to")
	}
	now, _ := registry.DigestIn(w.RunImage())
	return &pb.ImagePin{Image: w.Image, Digest: previous, Previous: now}, nil
}

// newest is the pin that has w run what its file's tag names now. The image it
// can go back to is the one it is pinned to; or, before its first update, the
// one a connected node runs, none if it runs on none.
func (u *imageUpdates) newest(ctx context.Context, w records.Workload) (*pb.ImagePin, error) {
	if _, fixed := registry.DigestIn(w.Image); fixed {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "its file names a digest")
	}
	digest, err := u.registry.Digest(ctx, w.Image)
	if err != nil {
		return nil, unreachable(err)
	}
	if now, pinned := pinnedTo(w); pinned {
		if now == digest {
			return nil, errUpToDate
		}
		return &pb.ImagePin{Image: w.Image, Digest: digest, Previous: now}, nil
	}
	copies, err := u.copies(ctx, w.Name)
	if err != nil {
		return nil, err
	}
	pin := &pb.ImagePin{Image: w.Image, Digest: digest}
	behind := slices.IndexFunc(copies, func(digests []string) bool { return !slices.Contains(digests, digest) })
	switch {
	case behind < 0 && len(copies) > 0:
		return nil, errUpToDate
	case behind >= 0 && len(copies[behind]) > 0:
		if pin.Previous, err = u.wholeImage(ctx, w.Image, copies[behind]); err != nil {
			return nil, err
		}
	}
	return pin, nil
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
func (u *imageUpdates) copies(ctx context.Context, name string) ([][]string, error) {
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
func (u *imageUpdates) wholeImage(ctx context.Context, image string, digests []string) (string, error) {
	if len(digests) == 1 {
		return digests[0], nil
	}
	whole, most := digests[0], 0
	for _, d := range digests {
		ref, err := registry.WithDigest(image, d)
		if err != nil {
			return "", err
		}
		platforms, err := u.registry.Platforms(ctx, ref)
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

// change has the nodes of w download image, and then pins w to it: the old
// image runs until then, and if a download fails, nothing changes. ctx ends as
// this node stops leading, which drops the change.
func (u *imageUpdates) change(ctx context.Context, w records.Workload, pin *pb.ImagePin, image string) {
	err := u.download(ctx, w.Name, image)
	if err == nil {
		err = u.pinTo(w, pin)
	}
	switch {
	case err == nil:
		u.log.Info("a container's image changed", "container", w.Name, "image", image)
		u.mu.Lock()
		delete(u.checks, w.Name)
		u.mu.Unlock()
	case ctx.Err() != nil, errors.Is(err, u.errs.NotLeader), errors.Is(err, u.errs.NoLeader):
		u.log.Info("a container's image didn't change: this node no longer leads", "container", w.Name, "image", image)
	default:
		u.log.Warn("a container's image didn't change", "container", w.Name, "image", image, "err", err)
		if err := u.fail(w, words(err)); err != nil {
			u.log.Error("why a container's image didn't change can't be shown", "container", w.Name, "err", err)
		}
	}
}

// fail keeps reason, why the change of w's image failed, with the container as
// it is now, unless it was removed since.
func (u *imageUpdates) fail(w records.Workload, reason string) error {
	now, ok, err := records.WorkloadNamed(u.node.Store(), w.Name)
	if err != nil || !ok || !now.Created.Equal(w.Created) {
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.failed[w.Name] = failedChange{of: imageNow(now), reason: reason}
	return nil
}

// download has each connected node of the container name download image, all at
// once, and returns once all have it, those that the container comes to
// meanwhile too. The first download that fails ends the others, and its error
// names the node.
func (u *imageUpdates) download(ctx context.Context, name, image string) error {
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

func (u *imageUpdates) pullOnEach(ctx context.Context, nodes []copyNode, image string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	for _, n := range nodes {
		wg.Go(func() {
			if err := u.pull(ctx, n.id, image); err != nil {
				cancel(fmt.Errorf("%s: %s", n.name, words(err)))
			}
		})
	}
	wg.Wait()
	return context.Cause(ctx)
}

// pinTo writes pin into the record of w, whose definition it leaves, if the
// container is still the one it was, and its file still names w's image.
func (u *imageUpdates) pinTo(w records.Workload, pin *pb.ImagePin) error {
	return changeRun(u.node, w.Name, func(now records.Workload, rec *pb.WorkloadRecord) error {
		switch {
		case !now.Created.Equal(w.Created):
			return noContainer(w.Name)
		case now.Image != w.Image:
			return errors.New("its file names another image")
		}
		rec.Pin = pin
		return nil
	})
}

// copyNode is a node a container is assigned to.
type copyNode struct {
	id   uuid.UUID
	name string
}

// nodesOf returns the connected nodes that the container name is assigned to,
// sorted by name.
func (u *imageUpdates) nodesOf(name string) ([]copyNode, error) {
	all, err := u.assigned()
	return all[name], err
}

// assigned returns the connected nodes that each container is assigned to,
// sorted by name, by the container's name.
func (u *imageUpdates) assigned() (map[string][]copyNode, error) {
	nodes, err := connectedNodes(u.node)
	if err != nil {
		return nil, err
	}
	assignments, err := records.Assignments(u.node.Store())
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

// downloads returns the images that nodes download for changes under way,
// by their containers' names.
func (u *imageUpdates) downloads() map[string]string {
	u.mu.Lock()
	defer u.mu.Unlock()
	downloads := maps.Clone(u.underWay)
	maps.DeleteFunc(downloads, func(_, image string) bool { return image == "" })
	return downloads
}

// imageStates is what the leader alone knows of the containers' images at one
// moment.
type imageStates struct {
	downloads map[string]string
	failed    map[string]failedChange
	checks    map[string]containerCheck
}

// states returns what this node knows of the containers' images: nothing
// unless it leads. Read before the store, it goes with the records: a change
// that ends in between shows as under way, and never as neither under way nor
// made.
func (u *imageUpdates) states() imageStates {
	if !u.node.IsLeader() {
		return imageStates{}
	}
	downloads := u.downloads()
	u.mu.Lock()
	defer u.mu.Unlock()
	return imageStates{downloads: downloads, failed: maps.Clone(u.failed), checks: maps.Clone(u.checks)}
}

// show adds to out, w as the API reports it, what s knows of its image.
func (s imageStates) show(out *pb.Workload, w records.Workload) {
	of := imageNow(w)
	if c, ok := s.checks[w.Name]; ok && c.of == of {
		out.ImageCheck = c.check
	}
	if _, ok := s.downloads[w.Name]; ok {
		out.ImageChange = &pb.ImageChange{State: pb.ImageChange_STATE_DOWNLOADING}
	} else if f, ok := s.failed[w.Name]; ok && f.of == of {
		out.ImageChange = &pb.ImageChange{State: pb.ImageChange_STATE_FAILED, Error: f.reason}
	}
}
