package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/workload"
)

// Paired storage on this node (the paired storage design, 5.3 to 5.6):
//   - pairedStorage is the reconciler's workload.Storage: each pass, it has
//     the storage-client, a process of its own, hold the paired storage of
//     this node's containers, and tells the gate what the client holds;
//   - the gate (storage.Gate) admits one node at a time to each folder this
//     node keeps, by the records and assignments it is given (pairedView),
//     and the storage server serves the folders to the node it admits, on
//     the port, over QUIC and TCP;
//   - the leader's housekeeping writes each container's record, has its
//     folders made on its node, and has the folders of a record marked for
//     erasure deleted (tendPaired).

// pairedCallTimeout bounds each call tendPaired makes of a storage node.
const pairedCallTimeout = 10 * time.Second

// storageClientTimeout bounds each call of the storage-client on its socket,
// which answers at once, from memory (callClient). A hung client fails the
// first call a Hold makes of it, which may wait behind the seed task's: it
// holds a pass up for PassInterval at most.
const storageClientTimeout = workload.PassInterval / 2

// callClient makes call, a call of the storage-client, with req, bounded by
// storageClientTimeout: a client that hangs fails the call, and only the
// containers with paired storage wait (callStorage), not the whole pass.
func callClient[Req, Resp any](ctx context.Context, c *Core, call func(context.Context, *Req) (*Resp, error), req *Req) (*Resp, error) {
	ctx, cancel := c.withTimeout(ctx, storageClientTimeout)
	defer cancel()
	resp, err := call(ctx, req)
	if err != nil && errors.Is(context.Cause(ctx), errTimedOut) {
		err = fmt.Errorf("no answer within %v: %w", storageClientTimeout, err)
	}
	return resp, err
}

// pairedStorage is the Core's workload.Storage: the storage-client on its
// socket in the data directory, and whether the gate has learned what it
// holds.
type pairedStorage struct {
	c      *Core
	client pbconnect.StorageClientServiceClient
	seeds  *failurelog.Log[struct{}] // of the seed task's tries (seedPaired)
	starts *failurelog.Log[struct{}] // of Hold's starts of the storage-client

	// mu serializes Hold, seed and release, so that no SetLocal drops a
	// record that a Hold has just claimed.
	mu     sync.Mutex
	seeded bool // the gate has been told what the storage-client holds
}

var _ workload.Storage = (*pairedStorage)(nil)

func newPairedStorage(c *Core) *pairedStorage {
	return &pairedStorage{
		c:      c,
		client: storage.NewLocalClient(c.cfg.DataDir),
		seeds:  failurelog.New[struct{}](c.cfg.Log, slog.LevelWarn, ""),
		starts: failurelog.New[struct{}](c.cfg.Log, slog.LevelWarn, ""),
	}
}

// Hold has the storage-client hold the paired storage of each container in
// list that has some, and let go of every other mount, and returns the state
// of each such container. A node with no paired storage and no storage-client
// does nothing. Otherwise the client is started, unless it runs this program,
// which returns once the client that runs now answers, never an old one whose
// mounts are going; and the gate learns what it holds first, if it hasn't
// (seed). A start that fails is logged, and the client asked all the same:
// the containers wait on its answer alone. The recovery is logged once a
// start succeeds and the client answers: the engine leaves a unit that is
// activating to systemd, as one restarting after a crash, and its start then
// says nothing of the client. A container is not asked of the client while
// its storage node was removed or isn't known, its record isn't prepared,
// or, kept on another node, that node's address isn't known; one kept on
// this node is first claimed from the gate. The gate is then told every
// record the client holds.
func (p *pairedStorage) Hold(ctx context.Context, list []workload.Spec) (map[string]workload.StorageState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var paired []workload.Spec
	for _, s := range list {
		if s.Paired != nil {
			paired = append(paired, s)
		}
	}
	if len(paired) == 0 {
		if running, err := p.clientRuns(); err != nil || !running {
			return nil, err
		}
	}
	startErr := p.c.cfg.Engine.StartStorageClient(ctx)
	if startErr != nil {
		p.starts.Failed(struct{}{}, "starting the storage-client failed", startErr)
	}
	if err := p.seedLocked(ctx); err != nil {
		return nil, err
	}
	states := make(map[string]workload.StorageState, len(paired))
	req := &pb.StorageClientServiceSyncRequest{}
	var asked []workload.Spec // in the order of req.Mounts
	for _, s := range paired {
		m, waits := p.mountOf(s)
		if m == nil {
			states[s.Name] = workload.StorageState{Detail: waits}
			continue
		}
		req.Mounts = append(req.Mounts, m)
		asked = append(asked, s)
	}
	resp, err := callClient(ctx, p.c, p.client.Sync, req)
	if err != nil {
		return nil, fmt.Errorf("daemon: sync the storage-client: %w", err)
	}
	if startErr == nil {
		p.starts.Recovered(struct{}{}, "starting the storage-client works again")
	}
	statuses := make(map[string]*pb.StorageMountStatus, len(resp.GetMounts()))
	for _, st := range resp.GetMounts() {
		statuses[st.GetContainer()] = st
	}
	for _, s := range asked {
		st, ok := statuses[s.Name]
		if !ok {
			return nil, fmt.Errorf("daemon: the storage-client gave no status for the mount of %s", s.Name)
		}
		if states[s.Name], err = p.stateOf(s, st); err != nil {
			return nil, err
		}
	}
	held, err := heldRecords(resp.GetMounts())
	if err != nil {
		return nil, err
	}
	p.c.gate.SetLocal(held)
	return states, nil
}

// waitsOn is the detail of a container whose paired storage waits to be
// mounted from node, its storage node: offline only while node isn't
// connected, as the page shows it. This node never is.
func (c *Core) waitsOn(node uuid.UUID) string {
	detail := "waiting for its storage on " + c.nodeLabel(node)
	if node != c.id.ID && !slices.ContainsFunc(c.table.Connected(), func(p membership.Peer) bool { return p.From == node }) {
		detail += ": offline"
	}
	return detail
}

// waitsPreparing is the detail of a container whose paired storage waits for
// its folders to be made on node.
func waitsPreparing(node string) string {
	return fmt.Sprintf("waiting for its storage on %s: preparing", node)
}

// waitsStopping is the detail of a container whose paired storage waits for
// the copy on holder, the node it ran on before, to stop.
func waitsStopping(holder string) string {
	return fmt.Sprintf("waiting for its storage: the old copy on %s is stopping", holder)
}

// waitsClosing is the detail of a container whose paired storage waits for
// its old mount to close.
const waitsClosing = "waiting for its storage: the old mount is closing"

// mountOf returns the mount of s, a container with paired storage, to ask of
// the storage-client; or, if it isn't to be asked, nil, and why it waits.
func (p *pairedStorage) mountOf(s workload.Spec) (*pb.StorageMount, string) {
	c, sp := p.c, s.Paired
	node := c.nodeLabel(sp.Node)
	if state, ok := c.view.state(sp.Node); !ok || state == pb.NodeState_NODE_STATE_REMOVED {
		// A node the view doesn't know was removed: housekeeping forgets a
		// removed node's record, and its paired records (tendPaired).
		return nil, "its storage node was removed"
	}
	if sp.Record == uuid.Nil || !sp.Prepared {
		return nil, waitsPreparing(node)
	}
	m := &pb.StorageMount{Container: s.Name, RecordId: sp.Record.String(), NodeId: sp.Node.String(), Paths: sp.Paths}
	if sp.Node == c.id.ID {
		holder, ok := c.gate.ClaimLocal(sp.Record)
		switch {
		case ok:
			return m, ""
		case holder == uuid.Nil:
			// The gate keeps no such record, or sees the container assigned
			// elsewhere: its view is of the records the list came from, so
			// only a newer list can say otherwise.
			return nil, "waiting for its storage: not granted here"
		}
		return nil, waitsStopping(c.nodeLabel(holder))
	}
	addr, ok := c.addressOf(sp.Node)
	if !ok {
		return nil, c.waitsOn(sp.Node)
	}
	m.Address = addr
	return m, ""
}

// stateOf returns the state of the paired storage of s, a container asked of
// the storage-client, by st, the client's status of its mount. A status that
// breaks the client's own rules is an error.
func (p *pairedStorage) stateOf(s workload.Spec, st *pb.StorageMountStatus) (workload.StorageState, error) {
	c, node := p.c, s.Paired.Node
	waits := func(detail string) (workload.StorageState, error) {
		return workload.StorageState{Detail: detail}, nil
	}
	if st.GetRecordId() != s.Paired.Record.String() {
		// The client lets the container's old record go first.
		return waits(waitsClosing)
	}
	switch st.GetState() {
	case pb.StorageMountState_STORAGE_MOUNT_STATE_READY:
		if st.GetHeldSince() == nil {
			return workload.StorageState{}, fmt.Errorf("daemon: the storage-client says the mount of %s is ready, and not since when", s.Name)
		}
		return workload.StorageState{Ready: true, Since: st.GetHeldSince().AsTime()}, nil
	case pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE:
		return waits(c.waitsOn(node))
	case pb.StorageMountState_STORAGE_MOUNT_STATE_WAITING:
		holder, err := uuid.Parse(st.GetHolder())
		if err != nil {
			return workload.StorageState{}, fmt.Errorf("daemon: the storage-client says the mount of %s waits for %q, which is no node ID", s.Name, st.GetHolder())
		}
		return waits(waitsStopping(c.nodeLabel(holder)))
	case pb.StorageMountState_STORAGE_MOUNT_STATE_MISSING:
		return waits(fmt.Sprintf("its stored data is missing on %s", c.nodeLabel(node)))
	case pb.StorageMountState_STORAGE_MOUNT_STATE_UNPREPARED:
		return waits(waitsPreparing(c.nodeLabel(node)))
	case pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED:
		return waits("can't mount its storage: " + st.GetDetail())
	case pb.StorageMountState_STORAGE_MOUNT_STATE_RELEASING:
		return waits(waitsClosing)
	}
	return workload.StorageState{}, fmt.Errorf("daemon: the storage-client gives the mount of %s the state %v", s.Name, st.GetState())
}

// heldRecords returns the records of mounts, which the storage-client holds,
// or is letting go of. Those kept on other nodes are among them: the gate
// keeps no folder of theirs, and so takes no notice of them.
func heldRecords(mounts []*pb.StorageMountStatus) ([]uuid.UUID, error) {
	held := make([]uuid.UUID, len(mounts))
	for i, m := range mounts {
		id, err := uuid.Parse(m.GetRecordId())
		if err != nil {
			return nil, fmt.Errorf("daemon: the storage-client holds the record %q, which is no record ID", m.GetRecordId())
		}
		held[i] = id
	}
	return held, nil
}

// clientRuns reports whether the storage-client runs, or ran and left its
// socket: the socket is there.
func (p *pairedStorage) clientRuns() (bool, error) {
	switch _, err := os.Stat(nodefiles.StorageSocketPath(p.c.cfg.DataDir)); {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("daemon: look for the storage-client's socket: %w", err)
	}
	return true, nil
}

// seed tells the gate, once, what the storage-client holds, which makes it
// ready (storage.Gate.SetLocal): with no client, nothing.
func (p *pairedStorage) seed(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seedLocked(ctx)
}

// seedLocked is seed, with p.mu held.
func (p *pairedStorage) seedLocked(ctx context.Context) error {
	if p.seeded {
		return nil
	}
	running, err := p.clientRuns()
	if err != nil {
		return err
	}
	var held []uuid.UUID
	if running {
		resp, err := callClient(ctx, p.c, p.client.Held, &pb.StorageClientServiceHeldRequest{})
		if err != nil {
			return fmt.Errorf("daemon: ask the storage-client what it holds: %w", err)
		}
		if held, err = heldRecords(resp.GetMounts()); err != nil {
			return err
		}
	}
	p.c.gate.SetLocal(held)
	p.seeded = true
	return nil
}

// release has the storage-client let go of every mount, as this node leaves
// its cluster: with no client, there is none.
func (p *pairedStorage) release(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if running, err := p.clientRuns(); err != nil || !running {
		return err
	}
	if _, err := callClient(ctx, p.c, p.client.Sync, &pb.StorageClientServiceSyncRequest{}); err != nil {
		return fmt.Errorf("daemon: have the storage-client let go of every mount: %w", err)
	}
	return nil
}

// seedPaired seeds the gate (pairedStorage.seed) at once, and then every
// workload.PassInterval until that works, logging the failures, and then
// waits for ctx to end. Until it works, or a Hold seeds it, the gate admits
// no one: a folder that this node's storage-client still holds must not be
// given to another node.
func (c *Core) seedPaired(ctx context.Context) error {
	tick := c.cfg.Clock.NewTicker(workload.PassInterval)
	defer tick.Stop()
	for {
		err := c.paired.seed(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err == nil {
			c.paired.seeds.Recovered(struct{}{}, "learning what the storage-client holds works again")
			break
		}
		c.paired.seeds.Failed(struct{}{}, "learning what the storage-client holds failed: this node serves no paired storage until it does, and tries again", err)
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C():
		}
	}
	<-ctx.Done()
	return nil
}

// pairedView is what the gate of node self knows (storage.View): the paired
// records it keeps, those marked for erasure among them, and the node that
// each container with one copy is assigned to.
func pairedView(self uuid.UUID, as []records.Assignment, ps []records.Paired) storage.View {
	v := storage.View{Folders: map[uuid.UUID]storage.Folder{}, Assigned: map[string]uuid.UUID{}}
	for _, p := range ps {
		if p.Node == self {
			v.Folders[p.ID] = storage.Folder{ID: p.ID, Container: p.Container, Created: p.Created, Erase: p.Erase}
		}
	}
	for _, a := range as {
		if len(a.Nodes) == 1 {
			v.Assigned[a.Name] = a.Nodes[0]
		}
	}
	return v
}

// specPaired returns the paired storage of w, as the spec of its container
// carries it: nil if it has none. Its record is the live one in ps of w on
// its storage node, if any, prepared once it records every path as made.
func specPaired(w records.Workload, ps []records.Paired) *workload.Paired {
	if len(w.Paired.Paths) == 0 {
		return nil
	}
	sp := &workload.Paired{Node: w.Paired.Node, Paths: w.Paired.Paths}
	if p, ok := records.LivePaired(ps, w.Name, w.Paired.Node); ok {
		sp.Record, sp.Prepared = p.ID, holdsAll(p.Created, w.Paired.Paths)
	}
	return sp
}

// holdsAll reports whether created, the paths of a record whose folders are
// made, holds every one of paths.
func holdsAll(created, paths []string) bool {
	for _, path := range paths {
		if !slices.Contains(created, path) {
			return false
		}
	}
	return true
}

// errPairedChanged is a write's condition failing as a paired record changed
// since tendPaired read it: the change wakes housekeeping, whose next run
// takes it in, so it is no failure.
var errPairedChanged = errors.New("daemon: the paired record changed")

// unchanged is the condition of a write that tendPaired makes from p, as it
// read it: p is still live, at its stamp.
func unchanged(p records.Paired) func(current store.Record, ok bool) error {
	return func(current store.Record, ok bool) error {
		if !ok || current.Stamp != p.Stamp {
			return errPairedChanged
		}
		return nil
	}
}

// pairedKey is the store key of the paired record id.
func pairedKey(id uuid.UUID) store.Key {
	return store.Key{Kind: store.KindPaired, ID: id.String()}
}

// tendPaired is the leader's housekeeping of paired storage, over s, the
// store this node holds. In turn, it:
//   - deletes each record whose node was removed, or isn't known: the cluster
//     forgets a removed node, and its data;
//   - writes a record for each container that keeps paired storage on an
//     approved node and has none there (records.LivePaired): a container
//     saved again takes over the record kept for its name; one with more
//     than one is logged (pairedDuplicates);
//   - has each record in use made on its node, while its folders aren't all
//     made, and records the paths made;
//   - has the folders of each record marked for erasure deleted on its node,
//     and then deletes the record.
//
// A failure of one goes on to the next, and the errors are joined.
func (c *Core) tendPaired(ctx context.Context, s *store.Store) error {
	ps, err := records.PairedRecords(s)
	if err != nil {
		return fmt.Errorf("daemon: load the paired records: %w", err)
	}
	ws, err := records.Workloads(s)
	if err != nil {
		return fmt.Errorf("daemon: load the workload records: %w", err)
	}
	var errs []error
	duplicates := map[string]error{}
	var live []records.Paired
	for _, p := range ps {
		if state, ok := c.view.state(p.Node); ok && state != pb.NodeState_NODE_STATE_REMOVED {
			live = append(live, p)
			continue
		}
		errs = append(errs, c.forgetPaired(p))
	}
	for _, w := range ws {
		if len(w.Paired.Paths) == 0 {
			continue
		}
		if state, _ := c.view.state(w.Paired.Node); state != pb.NodeState_NODE_STATE_APPROVED {
			continue
		}
		p, ok := records.LivePaired(live, w.Name, w.Paired.Node)
		if n := records.LivePairedCount(live, w.Name, w.Paired.Node); n > 1 {
			duplicates[w.Name] = fmt.Errorf("%d records, %s used", n, p.ID)
		}
		switch {
		case !ok:
			errs = append(errs, c.writePaired(w))
		case !holdsAll(p.Created, w.Paired.Paths):
			errs = append(errs, c.preparePaired(ctx, p, w.Paired.Paths))
		}
	}
	c.pairedDuplicates.Settle(duplicates, "duplicate paired records", "one paired record again")
	for _, p := range live {
		if p.Erase {
			errs = append(errs, c.erasePaired(ctx, p))
		}
	}
	return errors.Join(errs...)
}

// writePaired writes a new record of the paired storage of w, nothing made.
func (c *Core) writePaired(w records.Workload) error {
	id := uuid.New()
	value, err := records.PairedValue(id, &pb.PairedRecord{Container: w.Name, NodeId: w.Paired.Node.String()})
	if err != nil {
		return err
	}
	if err := c.Write(pairedKey(id), value); err != nil {
		return fmt.Errorf("daemon: write the paired record of %s: %w", w.Name, err)
	}
	return nil
}

// preparePaired has p's node make the folders of paths, and records the paths
// made, unless p changed meanwhile.
func (c *Core) preparePaired(ctx context.Context, p records.Paired, paths []string) error {
	service, err := c.pairedServiceOf(p.Node)
	if err != nil {
		return err
	}
	ctx, cancel := c.withTimeout(ctx, pairedCallTimeout)
	defer cancel()
	resp, err := service.Prepare(ctx, &pb.StorageServicePrepareRequest{RecordId: p.ID.String(), Container: p.Container, Paths: paths, Created: p.Created})
	if err != nil {
		return fmt.Errorf("daemon: make the folders of %s on %s: %w", p.Container, c.nodeLabel(p.Node), err)
	}
	if !holdsAll(resp.GetCreated(), p.Created) {
		return fmt.Errorf("daemon: %s answered that the folders of %s made are %q, which leaves out some it made before, %q", c.nodeLabel(p.Node), p.Container, resp.GetCreated(), p.Created)
	}
	rec := proto.CloneOf(p.Rec)
	rec.Created = resp.GetCreated()
	value, err := records.PairedValue(p.ID, rec)
	if err != nil {
		return err
	}
	if _, err := c.WriteIf(pairedKey(p.ID), value, unchanged(p)); err != nil && !errors.Is(err, errPairedChanged) {
		return fmt.Errorf("daemon: record the folders of %s made: %w", p.Container, err)
	}
	return nil
}

// erasePaired has p's node delete its folders, and then deletes p. The node
// waits for p's mark for deletion, which reaches it a moment after this
// node wrote it (storage.Server.Erase).
func (c *Core) erasePaired(ctx context.Context, p records.Paired) error {
	service, err := c.pairedServiceOf(p.Node)
	if err != nil {
		return err
	}
	ctx, cancel := c.withTimeout(ctx, pairedCallTimeout)
	defer cancel()
	if _, err := service.Erase(ctx, &pb.StorageServiceEraseRequest{RecordId: p.ID.String()}); err != nil {
		return fmt.Errorf("daemon: delete the stored data of %s on %s: %w", p.Container, c.nodeLabel(p.Node), err)
	}
	return c.forgetPaired(p)
}

// forgetPaired deletes p, unless it changed since it was read.
func (c *Core) forgetPaired(p records.Paired) error {
	if err := c.DeleteIf(pairedKey(p.ID), unchanged(p)); err != nil && !errors.Is(err, errPairedChanged) {
		return fmt.Errorf("daemon: delete the paired record of %s: %w", p.Container, err)
	}
	return nil
}

// pairedCalls are the calls tendPaired makes of a storage node: of this
// node's own storage server, in process, or of another node's StorageService.
type pairedCalls interface {
	Prepare(ctx context.Context, req *pb.StorageServicePrepareRequest) (*pb.StorageServicePrepareResponse, error)
	Erase(ctx context.Context, req *pb.StorageServiceEraseRequest) (*pb.StorageServiceEraseResponse, error)
}

// pairedServiceOf returns the paired storage calls of node id: this node's
// own storage server, or a StorageService client over the node client
// (storage.NewServiceClient).
func (c *Core) pairedServiceOf(id uuid.UUID) (pairedCalls, error) {
	if id == c.id.ID {
		return c.storageServer, nil
	}
	client, baseURL, ok := c.clientTo(id)
	if !ok {
		return nil, fmt.Errorf("daemon: the address of %s isn't known", c.nodeLabel(id))
	}
	return storage.NewServiceClient(client, baseURL), nil
}
