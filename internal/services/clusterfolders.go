package services

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/storage"
)

// The Cluster folders the services keep (spec §5.5): every leader-eligible
// node of a folder's list of copies keeps a copy of it in its services, and
// one of them, the copy in charge, logs each changing call and streams it
// to the others (storage.CopyInCharge), which apply it
// (storage.MirrorServer). The nodes the folder's container is assigned to
// reach the copy in charge through share sessions (storage.ShareServer),
// each a view of the copy of its own. SetClusterFolders tells the services every
// Cluster folder of the cluster, and each call replaces the last.
//
// Every node is reached through the daemon (nodes.go): the services call
// each at the daemon's address, which makes the call to the node named.

// folderKey is a Cluster folder: its path in its container.
type folderKey struct{ container, path string }

// clusterFolder is a Cluster folder, as SetClusterFolders names it
// (ServicesClusterFolder), checked.
type clusterFolder struct {
	key          folderKey
	shareID      uuid.UUID
	owner        uuid.UUID // the node whose copy is in charge
	generation   uint64
	previous     uuid.UUID // whose copy was in charge before; uuid.Nil for none
	previousGone bool
	copies       []uuid.UUID
	callers      []uuid.UUID
	created      time.Time // the container's creation
}

// clusterFolders is the Cluster folders the services keep, as SetClusterFolders
// last named them: their copies on this node, of which it runs the copies in
// charge (inCharge), keeps the others (MirrorServer), and serves the copies in
// charge to their callers (ShareServer).
type clusterFolders struct {
	dir        string
	daemonAddr string       // the daemon's host:port, at which the services reach every node
	nodes      *http.Client // calls other nodes through the daemon (throughDaemon)
	clock      clock.Clock
	log        *slog.Logger
	shares     *storage.ShareServer

	// setting serializes the SetClusterFolders calls (set), so that the last
	// MirrorServer view made is the last one set; publishing the updates
	// of the share view (publishShares), likewise; and claiming the claims
	// of the folders of the copies (claim), their releases, and the start
	// and end of their deletion (erase), and guards using, erasing and
	// settled. The deletion itself runs without it.
	setting    sync.Mutex
	publishing sync.Mutex
	claiming   sync.Mutex
	using      map[string]int  // by container: the claims its copies open hold
	erasing    map[string]bool // the containers whose copies are being deleted
	// settled holds, by container, the erased creations its last erase
	// was of, if it left no copy of them: no SetClusterFolders looks for them
	// again until they change (eraseCopies).
	settled map[string][]time.Time
	erases  *failurelog.Log[string]

	mu       sync.Mutex
	self     uuid.UUID             // the node the services run for; uuid.Nil until the first SetClusterFolders
	mirrors  *storage.MirrorServer // made as the first SetClusterFolders names self
	inCharge map[folderKey]*inCharge
	erased   map[string][]time.Time // by container: its creations removed with their data
	pinned   []ociregistry.Pinned   // the images of the registry that its sweep keeps, though no tag names them
	closed   bool
	// runners counts the runners of copies in charge (inCharge) under
	// way: those inCharge holds, and those a SetClusterFolders stopped, which may
	// still be closing their copies. Each starts under mu before closed is
	// set.
	runners sync.WaitGroup
}

// newClusterFolders returns the Cluster folders of services that keep their
// data in dir, and reach other nodes through nodes, at daemonAddr, their
// daemon's host:port. They keep none until the first SetClusterFolders.
func newClusterFolders(dir, daemonAddr string, nodes *http.Client, log *slog.Logger) *clusterFolders {
	// No folder of the machine's is ever served or asked about here
	// (clusterShares): the services serve the copies in charge alone.
	noFolders := func(uuid.UUID) bool { return false }
	return &clusterFolders{
		dir: dir, daemonAddr: daemonAddr, nodes: nodes, clock: clock.Real(), log: log,
		shares:   storage.NewShareServer(nil, noFolders, log),
		inCharge: map[folderKey]*inCharge{},
		using:    map[string]int{},
		erasing:  map[string]bool{},
		settled:  map[string][]time.Time{},
		erases:   failurelog.New[string](log, slog.LevelWarn, "container"),
	}
}

// set takes the Cluster folders req names, as SetClusterFolders states: it
// keeps a copy of each of the folders whose copies name this node, or that it
// was in charge of before, runs a copy in charge of each this node is in charge
// of, and lets go of every other. The copies of the containers req names erased
// are deleted once no copy of theirs is open (eraseCopies): those of a folder
// no longer named stay.
func (s *clusterFolders) set(req *pb.SetClusterFoldersRequest) error {
	told, err := checkSetClusterFolders(req)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	self := told.self
	s.setting.Lock()
	defer s.setting.Unlock()
	s.mu.Lock()
	switch {
	case s.closed:
		s.mu.Unlock()
		return connect.NewError(connect.CodeUnavailable, "services: they are stopping")
	case s.self == uuid.Nil:
		s.self = self
		s.mirrors = storage.NewMirrorServer(storage.MirrorConfig{
			Dir: s.dir, Self: self, Claim: s.claim, Hold: s.hold, Nodes: s.nodes,
			AddressOf: func(uuid.UUID) (string, bool) { return s.daemonAddr, true },
			Clock:     s.clock, Log: s.log,
		})
	case s.self != self:
		s.mu.Unlock()
		return connect.Errorf(connect.CodeFailedPrecondition, "services: they run for node %s, not %s: a node's services serve that node alone", s.self, self)
	}
	// Before any copy in charge starts: the registry is never swept without
	// them.
	s.erased, s.pinned = told.erased, told.pinned
	view := storage.MirrorView{}
	owned := map[folderKey]clusterFolder{}
	for _, f := range told.folders {
		if slices.Contains(f.copies, self) || f.previous == self {
			mc := view[f.key.container]
			mc.Owner, mc.Generation, mc.Created, mc.Nodes = f.owner, f.generation, f.created, f.copies
			mc.Folders = append(mc.Folders, f.key.path)
			view[f.key.container] = mc
		}
		if f.owner == self {
			owned[f.key] = f
		}
	}
	for key, r := range s.inCharge {
		if f, ok := owned[key]; ok && f.generation == r.generation && f.created.Equal(r.created) {
			r.set(f)
			delete(owned, key)
			continue
		}
		r.stop()
		delete(s.inCharge, key)
	}
	for key, f := range owned {
		s.inCharge[key] = s.startInCharge(f)
	}
	mirrors := s.mirrors
	s.mu.Unlock()
	mirrors.SetView(view)
	s.publishShares()
	s.eraseCopies()
	return nil
}

// errOldCopiesErased is claim's error while the copies of an earlier
// creation of a container, removed with its data, are still there.
var errOldCopiesErased = errors.New("services: the copies of an earlier container of the name, removed with its data, are still to be deleted")

// claim makes the folder of the copies of container, created then, ready
// to keep, as a copy in charge or another copy of it opens
// (storage.ClaimClusterCopies), and returns the release of the claim, which
// the copy calls once it has closed: the copies an earlier creation kept
// are taken, unless SetClusterFolders names it erased: then it is
// errOldCopiesErased, and they are deleted once no copy of theirs is open,
// as it is while they are being deleted (erase).
func (s *clusterFolders) claim(container string, created time.Time) (release func(), err error) {
	s.mu.Lock()
	erased := s.erased[container]
	s.mu.Unlock()
	s.claiming.Lock()
	defer s.claiming.Unlock()
	if s.erasing[container] {
		return nil, errOldCopiesErased
	}
	c, err := storage.ClaimClusterCopies(s.dir, container, created, erased)
	switch {
	case err != nil:
		return nil, err
	case c == storage.ClaimWaits:
		return nil, errOldCopiesErased
	case c == storage.ClaimedKept:
		s.log.Info("services: a container takes the Cluster copies kept from an earlier one of its name", "container", container)
	}
	s.using[container]++
	var once sync.Once
	return func() { once.Do(func() { s.release(container) }) }, nil
}

// release lets go of a claim of the folder of container's copies, as its
// copy has closed: the last one deletes the copies, if SetClusterFolders names
// their creation erased (erase).
func (s *clusterFolders) release(container string) {
	s.claiming.Lock()
	s.using[container]--
	last := s.using[container] == 0
	if last {
		delete(s.using, container)
	}
	s.claiming.Unlock()
	if last {
		s.erase(container)
	}
}

// eraseCopies deletes the copies of each container SetClusterFolders names erased
// that no copy open holds (erase), unless its last erase was of the same
// creations and left none (settled): the daemon calls SetClusterFolders every
// round, and the erased creations of a container are named for good. A
// copy of one is made only by a copy open as of it, which erases its
// copies as it closes (release).
func (s *clusterFolders) eraseCopies() {
	s.mu.Lock()
	erased := maps.Clone(s.erased)
	s.mu.Unlock()
	var due []string
	s.claiming.Lock()
	maps.DeleteFunc(s.settled, func(container string, _ []time.Time) bool {
		_, named := erased[container]
		return !named
	})
	for container, creations := range erased {
		if !sameCreations(s.settled[container], creations) {
			due = append(due, container)
		}
	}
	s.claiming.Unlock()
	for _, container := range due {
		s.erase(container)
	}
}

// sameCreations reports whether a and b, each naming a creation at most
// once, name the same creations.
func sameCreations(a, b []time.Time) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(t time.Time) bool {
		return !slices.ContainsFunc(b, t.Equal)
	})
}

// erase deletes this node's copies of the Cluster folders of container,
// with their logs, if they are of a creation SetClusterFolders names erased, no
// copy of theirs is open, and no other erase deletes them already
// (storage.ClusterCopiesErased, storage.EraseClusterCopies). The container
// is marked erasing meanwhile, which its claims refuse (claim), so the
// deletion runs without s.claiming, which the claims and releases of the
// other containers' copies take. One that leaves no copy of erased is
// settled; one that fails is logged, and the next SetClusterFolders tries again.
func (s *clusterFolders) erase(container string) {
	s.mu.Lock()
	erased := s.erased[container]
	s.mu.Unlock()
	s.claiming.Lock()
	if s.using[container] > 0 || s.erasing[container] {
		s.claiming.Unlock()
		return
	}
	delete(s.settled, container)
	due, err := storage.ClusterCopiesErased(s.dir, container, erased)
	if due {
		s.erasing[container] = true
	}
	s.claiming.Unlock()
	deleted := false
	if due {
		deleted, err = storage.EraseClusterCopies(s.dir, container, erased)
		s.claiming.Lock()
		delete(s.erasing, container)
		s.claiming.Unlock()
	}
	if err != nil {
		s.erases.Failed(container, "services: deleting the Cluster copies of a container removed with its data failed: the next SetClusterFolders tries again", err)
		return
	}
	s.claiming.Lock()
	s.settled[container] = erased
	s.claiming.Unlock()
	s.erases.Recovered(container, "services: deleting the Cluster copies of a container removed with its data works again")
	if deleted {
		s.log.Info("services: deleted the Cluster copies of a container removed with its data", "container", container)
	}
}

// hold holds the changing calls of this node's copy in charge of folder in
// container, for the MirrorServer (MirrorConfig.Hold).
func (s *clusterFolders) hold(ctx context.Context, container, folder string, send func(*pb.MirrorHold) error) error {
	open := s.copyInCharge(folderKey{container: container, path: folder})
	if open == nil {
		return fmt.Errorf("services: this node's copy in charge of %s in %s isn't open", folder, container)
	}
	return open.Hold(ctx, send)
}

// copyInCharge returns this node's copy in charge of the Cluster folder key,
// open, or nil while it has none open.
func (s *clusterFolders) copyInCharge(key folderKey) *storage.CopyInCharge {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.inCharge[key]; r != nil {
		return r.copy
	}
	return nil
}

// pinnedImages returns the images of the registry that SetClusterFolders last
// said are pinned.
func (s *clusterFolders) pinnedImages() []ociregistry.Pinned {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pinned
}

// publishShares sets the share view to the copies in charge open, each
// served to its callers: a session of a copy the view no longer has ends.
func (s *clusterFolders) publishShares() {
	s.publishing.Lock()
	defer s.publishing.Unlock()
	s.mu.Lock()
	view := storage.ShareView{}
	for _, r := range s.inCharge {
		if r.copy != nil {
			view[r.want.shareID.String()] = storage.ServedShare{Cluster: r.copy, Callers: r.want.callers}
		}
	}
	s.mu.Unlock()
	s.shares.SetView(view)
}

// positions returns how far each copy this node keeps has come, in order
// of container and folder: of each copy in charge open, its log; of every
// other, as the MirrorServer has it. None before the first SetClusterFolders.
func (s *clusterFolders) positions() []*pb.HeartbeatMirror {
	s.mu.Lock()
	self, mirrors := s.self, s.mirrors
	open := map[folderKey]*storage.CopyInCharge{}
	for key, r := range s.inCharge {
		if r.copy != nil {
			open[key] = r.copy
		}
	}
	s.mu.Unlock()
	if mirrors == nil {
		return nil
	}
	var out []*pb.HeartbeatMirror
	for key, c := range open {
		p := c.Position()
		out = append(out, &pb.HeartbeatMirror{
			Container: key.container, Folder: key.path, Generation: p.GetGeneration(), LogNumber: p.GetLogNumber(), Applied: p.GetLast(),
			NotSynced: p.GetNotSynced(), OwnerId: self.String(),
		})
	}
	for _, p := range mirrors.Positions() {
		if _, ok := open[folderKey{container: p.Container, path: p.Folder}]; ok {
			continue
		}
		m := &pb.HeartbeatMirror{
			Container: p.Container, Folder: p.Folder, Generation: p.Generation, LogNumber: p.LogNumber, Applied: p.Applied,
			Differs: p.Differs, CatchingUp: p.CatchingUp,
		}
		if p.Owner != uuid.Nil {
			m.OwnerId = p.Owner.String()
		}
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b *pb.HeartbeatMirror) int {
		return cmp.Or(cmp.Compare(a.GetContainer(), b.GetContainer()), cmp.Compare(a.GetFolder(), b.GetFolder()))
	})
	return out
}

// close lets go of every copy in charge, and returns once each closed, its
// calls ended and its log drained, as have those a SetClusterFolders let go of
// before; then closes the copies kept. Every SetClusterFolders after it is
// refused.
func (s *clusterFolders) close() {
	s.mu.Lock()
	s.closed = true
	for _, r := range s.inCharge {
		r.stop()
	}
	clear(s.inCharge)
	mirrors := s.mirrors
	s.mu.Unlock()
	s.runners.Wait()
	s.publishShares()
	if mirrors != nil {
		mirrors.Close()
	}
}

// storageClusterFolder is f as its copy in charge, on this node, opens it.
func (s *clusterFolders) storageClusterFolder(f clusterFolder) *pb.StorageClusterFolder {
	out := &pb.StorageClusterFolder{Paths: []string{f.key.path}, Generation: f.generation, OwnerId: f.owner.String(), Mirrors: s.mirrorsOf(f)}
	if f.previous != uuid.Nil {
		out.Previous, out.PreviousGone = s.reach(f.previous), f.previousGone
	}
	return out
}

// mirrorsOf is the other copies of f, which its copy in charge streams to.
func (s *clusterFolders) mirrorsOf(f clusterFolder) []*pb.StorageMirror {
	var out []*pb.StorageMirror
	for _, id := range f.copies {
		if id != f.owner {
			out = append(out, s.reach(id))
		}
	}
	return out
}

// reach is node id as a copy in charge calls it: at the daemon's address,
// named by its ID, which is all the services know of it.
func (s *clusterFolders) reach(id uuid.UUID) *pb.StorageMirror {
	return &pb.StorageMirror{NodeId: id.String(), Address: s.daemonAddr, NodeName: id.String()}
}

// mirrorService is MirrorService, as the services serve it to other nodes:
// their MirrorServer, which the first SetClusterFolders makes; before it, every
// call is Unavailable.
type mirrorService struct{ s *clusterFolders }

var _ pbconnect.MirrorServiceHandler = mirrorService{}

func (m mirrorService) server() (*storage.MirrorServer, error) {
	m.s.mu.Lock()
	defer m.s.mu.Unlock()
	if m.s.mirrors == nil {
		return nil, connect.NewError(connect.CodeUnavailable, "services: they keep no copy yet: their daemon hasn't told them the Cluster folders")
	}
	return m.s.mirrors, nil
}

func (m mirrorService) Apply(ctx context.Context, stream pbconnect.MirrorServiceApplyServerStream) error {
	s, err := m.server()
	if err != nil {
		return err
	}
	return s.Apply(ctx, stream)
}

func (m mirrorService) Listing(ctx context.Context, req *pb.MirrorServiceListingRequest, stream pbconnect.MirrorServiceListingServerStream) error {
	s, err := m.server()
	if err != nil {
		return err
	}
	return s.Listing(ctx, req, stream)
}

func (m mirrorService) Blocks(ctx context.Context, req *pb.MirrorServiceBlocksRequest, stream pbconnect.MirrorServiceBlocksServerStream) error {
	s, err := m.server()
	if err != nil {
		return err
	}
	return s.Blocks(ctx, req, stream)
}

func (m mirrorService) Read(ctx context.Context, req *pb.MirrorServiceReadRequest) (*pb.MirrorServiceReadResponse, error) {
	s, err := m.server()
	if err != nil {
		return nil, err
	}
	return s.Read(ctx, req)
}

func (m mirrorService) Hold(ctx context.Context, req *pb.MirrorServiceHoldRequest, stream pbconnect.MirrorServiceHoldServerStream) error {
	s, err := m.server()
	if err != nil {
		return err
	}
	return s.Hold(ctx, req, stream)
}

func (m mirrorService) Log(ctx context.Context, req *pb.MirrorServiceLogRequest, stream pbconnect.MirrorServiceLogServerStream) error {
	s, err := m.server()
	if err != nil {
		return err
	}
	return s.Log(ctx, req, stream)
}

// clusterShares is ShareService, as the services serve it to other nodes:
// sessions of the copies in charge alone. No folder of the machine's is
// checked or listed here: the node's daemon does that.
type clusterShares struct{ *storage.ShareServer }

var _ pbconnect.ShareServiceHandler = clusterShares{}

func (clusterShares) Check(context.Context, *pb.ShareServiceCheckRequest) (*pb.ShareServiceCheckResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, "services: they check no folder: the node's daemon does")
}

func (clusterShares) Browse(context.Context, *pb.ShareServiceBrowseRequest) (*pb.ShareServiceBrowseResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, "services: they list no folder: the node's daemon does")
}
