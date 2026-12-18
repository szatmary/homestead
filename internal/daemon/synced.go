package daemon

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/placement"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// The Synced folders of containers (spec §5.5): every leader-eligible node
// keeps a copy of each in its services, and one copy, which the leader
// picks among them, is in charge of it (pickCopyInCharge): it logs each
// changing call and streams it to the others. A container on any node
// mounts each of its Synced folders as a share of its own, from the copy in
// charge, through that node's daemon (folderStorage.mountOf, shareRouter).
//
// The daemon of each leader-eligible node tells its services every Synced
// folder of the cluster, from its store's records, and asks them how far
// their copies have come, which its heartbeats carry, and the leader picks
// the copy in charge by (feedServices).
//
// The cluster's system folders (records.SystemFolders), the registry's and
// the KV's, are Synced folders of its own, which no container has: each is
// fed, and its copy in charge picked and moved, as a container's folders
// are (syncedHolders), but none is placed, and nothing mounts one. The
// services in charge of the registry's folder serve the registry
// (registry.go), and those in charge of the KV's, the KV (kv.go): this
// node's calls of either go where routeToCopyInCharge says.

// syncedHolders returns ws, the containers, and the system folders after
// them, each as the workload of no container that keeps it: under its
// reserved name, with no callers, and with its fixed creation. They are
// everything whose Synced folders the services keep, and whose copy in
// charge the leader picks. ws is left as it is.
func syncedHolders(ws []records.Workload) []records.Workload {
	out := slices.Clip(ws)
	for _, f := range records.SystemFolders {
		out = append(out, records.Workload{Name: f.Name, Synced: []string{f.Folder}, Created: f.Created})
	}
	return out
}

// setSystemOwners keeps the node whose copy of each system folder is in
// charge, as synced, the synced records this node takes in, name them: a
// folder that none names has none.
func (c *Core) setSystemOwners(synced []records.Synced) {
	owners := map[string]uuid.UUID{}
	for _, r := range synced {
		if _, ok := records.SystemFolderNamed(r.Name); ok {
			owners[r.Name] = r.Owner
		}
	}
	c.systemOwners.Store(&owners)
}

// systemOwner returns the node whose copy of the system folder name is in
// charge, as setSystemOwners last kept it; ok is false for none.
func (c *Core) systemOwner(name string) (owner uuid.UUID, ok bool) {
	owners := c.systemOwners.Load()
	if owners == nil {
		return uuid.Nil, false
	}
	owner, ok = (*owners)[name]
	return owner, ok
}

// servicesRoute is where a call to the services in charge of a system
// folder goes from this node: its path, under base's, at base's scheme and
// host, through next, to the services of owner, the node whose copy of the
// folder is in charge.
type servicesRoute struct {
	here  bool // to this node's own services
	owner uuid.UUID
	base  url.URL
	next  http.RoundTripper
}

// to returns where a call at path goes.
func (rt servicesRoute) to(path string) *url.URL {
	return &url.URL{Scheme: rt.base.Scheme, Host: rt.base.Host, Path: rt.base.Path + path}
}

// ownServices is the route of a call to this node's services, through
// their port's client, which sends the token.
func (c *Core) ownServices() servicesRoute {
	return servicesRoute{
		here:  true,
		owner: c.id.ID,
		base:  url.URL{Scheme: c.servicesURL.Scheme, Host: c.servicesURL.Host},
		next:  c.cfg.Services.HTTP().Transport,
	}
}

// routeToCopyInCharge returns where a call to the services in charge of
// the system folder name goes from this node, by the synced records it
// took in last (setSystemOwners): to its own services, if their copy of
// the folder is in charge; or else, over the node client, to the node
// whose copy is, under servicesPrefix, whose daemon sends it on to its
// services (intoRegistry, intoServices). It is an error while no copy is
// in charge, or the one in charge is on a node removed, or one whose
// address isn't known, or on this node while it holds no store, and runs
// no services.
func (c *Core) routeToCopyInCharge(name string) (servicesRoute, error) {
	owner, ok := c.systemOwner(name)
	switch {
	case !ok:
		return servicesRoute{}, fmt.Errorf("daemon: no copy of the %s's folder is in charge yet", name)
	case owner == c.id.ID && c.held.Load() == nil:
		return servicesRoute{}, fmt.Errorf("daemon: this node's copy of the %s's folder is in charge, but the node holds no store now, and runs no services", name)
	case owner == c.id.ID:
		return c.ownServices(), nil
	}
	if state, _ := c.view.state(owner); state == pb.NodeState_NODE_STATE_REMOVED {
		return servicesRoute{}, fmt.Errorf("daemon: the %s's copy in charge is on %s, which was removed", name, c.nodeLabel(owner))
	}
	addr, known := c.addressOf(owner)
	if !known {
		return servicesRoute{}, fmt.Errorf("daemon: the %s's copy in charge is on %s, whose address isn't known", name, c.nodeLabel(owner))
	}
	return servicesRoute{
		owner: owner,
		base:  url.URL{Scheme: "https", Host: addr, Path: servicesPrefix},
		next:  callsTo{node: owner, next: c.h3.Client.Transport},
	}, nil
}

// syncedFeed is what the daemon last heard from its services of the
// copies they keep, and when.
type syncedFeed struct {
	client pbconnect.ServicesServiceClient
	clock  clock.Clock
	// starting logs the rounds that fail before the services first
	// answer, at Info: their container starts as the daemon does, and the
	// Doctor's Services row says why they don't answer if they never do.
	// failures logs those that fail after, at Warn.
	starting, failures *failurelog.Log[struct{}]

	mu        sync.Mutex
	positions []membership.MirrorPosition // as the services' last Status gave them; none while the feed doesn't run
	// asking says the feed runs. answered is the clock's Elapsed when the
	// services last answered a round, or when the feed began, if they
	// haven't since.
	asking   bool
	answered time.Duration
}

func newSyncedFeed(c *Core) *syncedFeed {
	return &syncedFeed{
		client:   pbconnect.NewServicesServiceClient(connect.NewClient(connecthttp.NewTransport(c.cfg.Services.HTTP(), c.cfg.Services.URL()))),
		clock:    c.cfg.Clock,
		starting: failurelog.New[struct{}](c.cfg.Log, slog.LevelInfo, ""),
		failures: failurelog.New[struct{}](c.cfg.Log, slog.LevelWarn, ""),
	}
}

// runSyncedFeed tells this node's services the Synced folders, and asks
// how far their copies have come (feedServices), at once, after each store
// change that may change them (wakeSyncedFeed), and every
// membership.Interval, until ctx ends. A round that fails is logged, once
// until one works again (syncedFeed's starting and failures); the
// heartbeats carry the last positions heard meanwhile, and how long the
// services have been silent (servicesSilentFor). As it ends, they carry
// neither.
func (c *Core) runSyncedFeed(ctx context.Context) error {
	c.synced.markAnswered() // the silence counts from the feed's start
	defer c.synced.stop()
	tick := c.cfg.Clock.NewTicker(membership.Interval)
	defer tick.Stop()
	answered := false // a round worked
	for {
		select {
		case <-c.syncedFeedDue:
		default:
		}
		err := c.feedServices(ctx)
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil && !answered:
			c.synced.starting.Failed(struct{}{}, "the services don't answer yet: they are told the Synced folders once they do", err)
		case err != nil:
			c.synced.failures.Failed(struct{}{}, "telling the services the Synced folders failed: they keep what they were told last", err)
		default:
			answered = true
			c.synced.markAnswered()
			c.synced.failures.Recovered(struct{}{}, "telling the services the Synced folders works again")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-c.syncedFeedDue:
		case <-tick.C():
		}
	}
}

// wakeSyncedFeed tells the feed that a store change calls for a round,
// unless one is called for already.
func (c *Core) wakeSyncedFeed() { wake(c.syncedFeedDue) }

// feedServices tells this node's services the Synced folders, as its store
// holds them now (syncedFolders), and keeps how far their copies have
// come, as their Status answers.
func (c *Core) feedServices(ctx context.Context) error {
	req, err := c.syncedFolders(c.Store())
	if err != nil {
		return err
	}
	if _, err := c.synced.client.SetSynced(ctx, req); err != nil {
		return fmt.Errorf("daemon: tell the services the Synced folders: %w", err)
	}
	st, err := c.synced.client.Status(ctx, &pb.ServicesStatusRequest{})
	if err != nil {
		return fmt.Errorf("daemon: ask the services how far their copies have come: %w", err)
	}
	positions, err := membership.DecodeMirrors(st.GetPositions())
	if err != nil {
		return fmt.Errorf("daemon: the services' positions: %w", err)
	}
	c.synced.setPositions(positions)
	return nil
}

// syncedFolders returns the SetSynced that tells this node's services the
// Synced folders of the records in s (services.proto): the folders of each
// container, and the system folders (syncedHolders), whose synced record
// names a copy in charge, each copied on every leader-eligible node, and
// served to the nodes the container is assigned to, with the copy in
// charge before, and whether it is gone (previousGone); and the creations
// of the containers removed with their data, whose copies the services
// delete. A
// folder whose copy in charge keeps no copy, as on a node made a worker
// since, is left out: the leader moves its charge (pickCopyInCharge), and
// the services would refuse it.
func (c *Core) syncedFolders(s *store.Store) (*pb.SetSyncedRequest, error) {
	ws, err := records.Workloads(s)
	if err != nil {
		return nil, fmt.Errorf("daemon: load the workload records: %w", err)
	}
	as, err := records.Assignments(s)
	if err != nil {
		return nil, fmt.Errorf("daemon: load the assignment records: %w", err)
	}
	all, err := records.SyncedAll(s)
	if err != nil {
		return nil, fmt.Errorf("daemon: load the synced records: %w", err)
	}
	erased, err := records.Erased(s)
	if err != nil {
		return nil, fmt.Errorf("daemon: load the erase records: %w", err)
	}
	copies, err := leaderEligible(s)
	if err != nil {
		return nil, err
	}
	copyIDs := make([]string, len(copies))
	for i, id := range copies {
		copyIDs[i] = id.String()
	}
	req := &pb.SetSyncedRequest{SelfNode: c.id.ID.String()}
	for _, w := range syncedHolders(ws) {
		i := slices.IndexFunc(all, func(r records.Synced) bool { return r.Name == w.Name })
		if len(w.Synced) == 0 || i < 0 || !slices.Contains(copies, all[i].Owner) {
			continue
		}
		r := all[i]
		var callers []string
		if j := slices.IndexFunc(as, func(a records.Assignment) bool { return a.Name == w.Name }); j >= 0 {
			for _, id := range as[j].Nodes {
				callers = append(callers, id.String())
			}
		}
		for _, path := range slices.Sorted(slices.Values(w.Synced)) {
			f := &pb.ServicesSynced{
				Container: w.Name, Path: path, ShareId: records.SyncedShareID(w.Name, path).String(), Owner: r.Owner.String(),
				Generation: r.Generation, Copies: copyIDs, Callers: callers, Created: timestamppb.New(w.Created),
			}
			if r.Previous != uuid.Nil {
				f.Previous, f.PreviousGone = r.Previous.String(), c.previousGone(r.Previous, copies)
			}
			req.Folders = append(req.Folders, f)
		}
	}
	for _, e := range erased {
		req.Erased = append(req.Erased, &pb.ServicesErased{Container: e.Name, Created: timestamppb.New(e.Created)})
	}
	return req, nil
}

// leaderEligible returns the leader-eligible nodes of the node records in s
// (records.Replicators), in order of ID: each keeps a copy of every Synced
// folder in its services.
func leaderEligible(s *store.Store) ([]uuid.UUID, error) {
	recs, err := records.Replicators(s)
	if err != nil {
		return nil, fmt.Errorf("daemon: load the node records: %w", err)
	}
	out := make([]uuid.UUID, len(recs))
	for i, rec := range recs {
		out[i] = uuid.MustParse(rec.GetId()) // records.Nodes checked that it is a UUID
	}
	slices.SortFunc(out, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	return out, nil
}

// previousGone reports whether previous, the copy in charge before the
// current one, as a synced record names it, is gone, and the current one
// starts without its calls: none is named, the cluster counts it gone
// (gone), or it isn't among copies, the leader-eligible nodes, as a
// worker's services are removed.
func (c *Core) previousGone(previous uuid.UUID, copies []uuid.UUID) bool {
	return previous == uuid.Nil || c.gone(previous) || !slices.Contains(copies, previous)
}

// pickCopyInCharge picks the copy in charge of the Synced folders of w, if it
// has some, among the leader-eligible nodes of in, wherever w runs, with
// off, if set, left out (placement.CopyInCharge), and returns its node:
// uuid.Nil for none. A copy in charge that moves, or the first, has w's
// synced record written, naming it: with the copy in charge before as
// previous if that one started in charge, by the nodes' positions
// (startedInCharge), and the previous one the record names otherwise
// (records.NextSynced). With no copy that can take charge, the record
// stays as it is, and the folders wait.
func (c *Core) pickCopyInCharge(w records.Workload, in placementInput, off uuid.UUID) (uuid.UUID, error) {
	if len(w.Synced) == 0 {
		return uuid.Nil, nil
	}
	current, ok := in.synced[w.Name]
	copies := make([]uuid.UUID, len(in.copies))
	for i, n := range in.copies {
		copies[i] = n.ID
	}
	charge := placement.Charge{Folders: w.Synced, Exclude: off, Positions: positionsOfContainer(w.Name, in.positions)}
	if ok {
		charge.Current, charge.PreviousGone = current.Owner, c.previousGone(current.Previous, copies)
	}
	inCharge, found := placement.CopyInCharge(in.copies, charge)
	switch {
	case !found && ok:
		return current.Owner, nil
	case !found:
		return uuid.Nil, nil
	case ok && inCharge == current.Owner:
		return inCharge, nil
	}
	r, err := records.NextSynced(w.Name, current, ok, inCharge, ok && startedInCharge(current, in.positions))
	if err != nil {
		return uuid.Nil, err
	}
	if err := c.Write(r.Key, r.Value); err != nil {
		return uuid.Nil, fmt.Errorf("daemon: write the synced record of %s: %w", w.Name, err)
	}
	return inCharge, nil
}

// startedInCharge reports whether the copy in charge r names started in
// charge of its Synced folders, at r's generation, by positions, the
// latest each node reported, connected or not: some node's copy holds the
// log of that copy in charge of that generation, its own or another's,
// which takes that log only once the copy in charge opens. A removed
// node's reports are gone, as are those of one unheard since this node
// began leading, but the other copies' still say. One whose takeover
// waits, or was cut off, has no log of its own: it never opened as r's.
func startedInCharge(r records.Synced, positions map[uuid.UUID][]membership.MirrorPosition) bool {
	for _, ps := range positions {
		if slices.ContainsFunc(ps, func(p membership.MirrorPosition) bool {
			return p.Container == r.Name && p.Owner == r.Owner && p.Generation == r.Generation && p.LogNumber != 0
		}) {
			return true
		}
	}
	return false
}

// copyPositions returns how far the copies of Synced folders on nodes, the
// leader-eligible ones, have come, by node: this node's as its services
// last said (servicesPositions), and a peer's as its latest heartbeat
// reports them, whether it is still connected or not. A peer never heard
// from reports none.
func (c *Core) copyPositions(nodes []uuid.UUID) map[uuid.UUID][]membership.MirrorPosition {
	out := make(map[uuid.UUID][]membership.MirrorPosition, len(nodes))
	for _, id := range nodes {
		if id == c.id.ID {
			out[id] = c.servicesPositions()
		} else if p, heard := c.table.Peer(id); heard {
			out[id] = p.Mirrors
		}
	}
	return out
}

// positionsOfContainer returns the positions, by node, of the copies of
// the Synced folders of the container name, of all in positions.
func positionsOfContainer(name string, positions map[uuid.UUID][]membership.MirrorPosition) map[uuid.UUID][]membership.MirrorPosition {
	out := map[uuid.UUID][]membership.MirrorPosition{}
	for node, ps := range positions {
		for _, p := range ps {
			if p.Container == name {
				out[node] = append(out[node], p)
			}
		}
	}
	return out
}

// setPositions keeps positions, how far the services' copies have come.
func (f *syncedFeed) setPositions(positions []membership.MirrorPosition) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.positions = positions
}

// markAnswered notes that the feed asks the services, and that they
// answer now.
func (f *syncedFeed) markAnswered() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asking, f.answered = true, f.clock.Elapsed()
}

// stop forgets the positions and the last answer, as the feed ends.
func (f *syncedFeed) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.positions, f.asking, f.answered = nil, false, 0
}

// servicesSilentFor returns how long this node's services haven't
// answered its feed (syncedFeed's answered), in elapsed time, which a jump
// of the wall clock doesn't move, as its heartbeats carry it: 0 while the
// feed doesn't run. The clock is read under the lock, after any answer
// noted before, so the time is never negative.
func (c *Core) servicesSilentFor() time.Duration {
	c.synced.mu.Lock()
	defer c.synced.mu.Unlock()
	if !c.synced.asking {
		return 0
	}
	return c.synced.clock.Elapsed() - c.synced.answered
}

// servicesSilent returns how long node id's services have gone without
// answering their daemon, as this node knows at now: its own as its feed
// says (servicesSilentFor), and a peer's as its latest heartbeat says
// (membership.Peer.ServicesSilent). A silence under membership.DownAfter,
// as rounds come every membership.Interval, is none: the services answer.
func (c *Core) servicesSilent(id uuid.UUID, now time.Time) time.Duration {
	var silent time.Duration
	if id == c.id.ID {
		silent = c.servicesSilentFor()
	} else if p, heard := c.table.Peer(id); heard {
		silent = p.ServicesSilent(now)
	}
	if silent < membership.DownAfter {
		return 0
	}
	return silent
}

// servicesPositions returns how far the copies this node's services keep
// have come, as they last said, in order of container and folder, as its
// heartbeats carry them: none on a node that runs no services.
func (c *Core) servicesPositions() []membership.MirrorPosition {
	c.synced.mu.Lock()
	defer c.synced.mu.Unlock()
	return slices.Clone(c.synced.positions)
}

// gone reports whether the cluster counts node id gone, as placement counts
// a copy in charge that loses charge: removed; its services silent for
// placement.MoveAfter (servicesSilent); or, for a peer, not heard from for
// placement.MoveAfter, since its latest heartbeat arrived, or, if none has
// since this node became a member, since then. A connected node was heard
// from within membership.DownAfter, as this node always is by itself. A
// new copy in charge starts without the previous one's calls only then.
func (c *Core) gone(id uuid.UUID) bool {
	if state, _ := c.view.state(id); state == pb.NodeState_NODE_STATE_REMOVED {
		return true
	}
	now := c.cfg.Clock.Now()
	if c.servicesSilent(id, now) >= placement.MoveAfter {
		return true
	}
	if id == c.id.ID {
		return false
	}
	since := c.memberSince
	if p, heard := c.table.Peer(id); heard {
		since = p.LastSeen
	}
	return now.Sub(since) >= placement.MoveAfter
}
