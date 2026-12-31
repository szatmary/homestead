package daemon

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"log/slog"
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
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/placement"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/store"
)

// The Cluster folders of containers (spec §5.5): every leader-eligible node
// keeps a copy of each in its services, and one copy, which the leader
// picks among them, is in charge of it (pickCopyInCharge): it logs each
// changing call and streams it to the others. A container on any node
// mounts each of its Cluster folders as a share of its own, from the copy in
// charge, through that node's daemon (folderStorage.mountOf, shareRouter).
//
// The daemon of each leader-eligible node tells its services every Cluster
// folder of the cluster, from its store's records, and asks them how far
// their copies have come, which its heartbeats carry, and the leader picks
// the copy in charge by (feedServices). The cluster's system folders are
// among them (systemfolders.go).

// clusterFoldersFeed is what the daemon last heard from its services of the
// copies they keep, and when.
type clusterFoldersFeed struct {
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

func newClusterFoldersFeed(c *Core) *clusterFoldersFeed {
	return &clusterFoldersFeed{
		client:   pbconnect.NewServicesServiceClient(connect.NewClient(connecthttp.NewTransport(c.cfg.Services.HTTP(), c.cfg.Services.URL()))),
		clock:    c.cfg.Clock,
		starting: failurelog.New[struct{}](c.cfg.Log, slog.LevelInfo, ""),
		failures: failurelog.New[struct{}](c.cfg.Log, slog.LevelWarn, ""),
	}
}

// runClusterFoldersFeed tells this node's services the Cluster folders, and asks
// how far their copies have come (feedServices), at once, after each store
// change that may change them (wakeClusterFoldersFeed), and every
// membership.Interval, until ctx ends. A round that fails is logged, once
// until one works again (clusterFoldersFeed's starting and failures); the
// heartbeats carry the last positions heard meanwhile, and how long the
// services have been silent (servicesSilentFor). As it ends, they carry
// neither.
func (c *Core) runClusterFoldersFeed(ctx context.Context) error {
	c.clusterFeed.markAnswered() // the silence counts from the feed's start
	defer c.clusterFeed.stop()
	tick := c.cfg.Clock.NewTicker(membership.Interval)
	defer tick.Stop()
	answered := false // a round worked
	for {
		select {
		case <-c.clusterFoldersFeedDue:
		default:
		}
		err := c.feedServices(ctx)
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil && !answered:
			c.clusterFeed.starting.Failed(struct{}{}, "the services don't answer yet: they are told the Cluster folders once they do", err)
		case err != nil:
			c.clusterFeed.failures.Failed(struct{}{}, "telling the services the Cluster folders failed: they keep what they were told last", err)
		default:
			answered = true
			c.clusterFeed.markAnswered()
			c.clusterFeed.failures.Recovered(struct{}{}, "telling the services the Cluster folders works again")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-c.clusterFoldersFeedDue:
		case <-tick.C():
		}
	}
}

// wakeClusterFoldersFeed tells the feed that a store change calls for a round,
// unless one is called for already.
func (c *Core) wakeClusterFoldersFeed() { wake(c.clusterFoldersFeedDue) }

// feedServices tells this node's services the Cluster folders, as its store
// holds them now (clusterFolders), and keeps how far their copies have
// come, as their Status answers.
func (c *Core) feedServices(ctx context.Context) error {
	req, err := c.clusterFolders(c.Store())
	if err != nil {
		return err
	}
	if _, err := c.clusterFeed.client.SetClusterFolders(ctx, req); err != nil {
		return fmt.Errorf("daemon: tell the services the Cluster folders: %w", err)
	}
	st, err := c.clusterFeed.client.Status(ctx, &pb.ServicesStatusRequest{})
	if err != nil {
		return fmt.Errorf("daemon: ask the services how far their copies have come: %w", err)
	}
	positions, err := membership.DecodeMirrors(st.GetPositions())
	if err != nil {
		return fmt.Errorf("daemon: the services' positions: %w", err)
	}
	c.clusterFeed.setPositions(positions)
	return nil
}

// clusterFolders returns the SetClusterFolders that tells this node's services
// the Cluster folders of the records in s (services.proto): the folders of each
// container, and the system folders (clusterFoldersHolders), whose
// cluster-folders record names a copy in charge, each copied on every
// leader-eligible node, and served to the nodes the container is assigned to,
// with the copy in charge before, and whether it is gone (previousGone); and
// the creations of the containers removed with their data, whose copies the
// services delete. A folder whose copy in charge keeps no copy, as on a node
// made a worker since, is left out: the leader moves its charge
// (pickCopyInCharge), and the services would refuse it. It names the images
// of the cluster's registry that the containers pin, or download, too
// (pinnedImages).
func (c *Core) clusterFolders(s *store.Store) (*pb.SetClusterFoldersRequest, error) {
	// Read before the containers: an update that ends in between is in them.
	images, err := records.ImageStates(s)
	if err != nil {
		return nil, fmt.Errorf("daemon: load the image-state records: %w", err)
	}
	ws, err := records.Workloads(s)
	if err != nil {
		return nil, fmt.Errorf("daemon: load the workload records: %w", err)
	}
	as, err := records.Assignments(s)
	if err != nil {
		return nil, fmt.Errorf("daemon: load the assignment records: %w", err)
	}
	all, err := records.ClusterFoldersAll(s)
	if err != nil {
		return nil, fmt.Errorf("daemon: load the cluster-folders records: %w", err)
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
	req := &pb.SetClusterFoldersRequest{SelfNode: c.id.ID.String()}
	for _, w := range clusterFoldersHolders(ws) {
		i := slices.IndexFunc(all, func(r records.ClusterFolders) bool { return r.Name == w.Name })
		if len(w.Cluster) == 0 || i < 0 || !slices.Contains(copies, all[i].Owner) {
			continue
		}
		r := all[i]
		var callers []string
		if j := slices.IndexFunc(as, func(a records.Assignment) bool { return a.Name == w.Name }); j >= 0 {
			for _, id := range as[j].Nodes {
				callers = append(callers, id.String())
			}
		}
		for _, path := range slices.Sorted(slices.Values(w.Cluster)) {
			f := &pb.ServicesClusterFolder{
				Container: w.Name, Path: path, ShareId: records.ClusterShareID(w.Name, path).String(), Owner: r.Owner.String(),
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
	req.PinnedImages = pinnedImages(ws, images)
	return req, nil
}

// pinnedImages returns the images of the cluster's registry that are kept for
// ws, the containers (records.KeptImages), and named by their digest, sorted,
// each once: the registry's sweep keeps them, whatever its tags name. A file
// may name what the registry can't hold, which there is nothing to keep of.
func pinnedImages(ws []records.Workload, states []records.ImageState) []*pb.ServicesPinnedImage {
	var pinned []*pb.ServicesPinnedImage
	for _, w := range ws {
		for _, image := range records.KeptImages(w, states) {
			repo, ours := registry.ClusterRepository(image)
			digest, ok := registry.DigestIn(image)
			if !ours || !ok || ociregistry.CheckName(repo) != nil || ociregistry.CheckDigest(digest) != nil {
				continue
			}
			pinned = append(pinned, &pb.ServicesPinnedImage{Repository: repo, Digest: digest})
		}
	}
	byName := func(a, b *pb.ServicesPinnedImage) int {
		return cmp.Or(cmp.Compare(a.GetRepository(), b.GetRepository()), cmp.Compare(a.GetDigest(), b.GetDigest()))
	}
	slices.SortFunc(pinned, byName)
	return slices.CompactFunc(pinned, func(a, b *pb.ServicesPinnedImage) bool { return byName(a, b) == 0 })
}

// leaderEligible returns the leader-eligible nodes of the node records in s
// (records.Replicators), in order of ID: each keeps a copy of every Cluster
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
// current one, as a cluster-folders record names it, is gone, and the current one
// starts without its calls: none is named, the cluster counts it gone
// (gone), or it isn't among copies, the leader-eligible nodes, as a
// worker's services are removed.
func (c *Core) previousGone(previous uuid.UUID, copies []uuid.UUID) bool {
	return previous == uuid.Nil || c.gone(previous) || !slices.Contains(copies, previous)
}

// pickCopyInCharge picks the copy in charge of the Cluster folders of w, if it
// has some, among the leader-eligible nodes of in, wherever w runs, with
// off, if set, left out (placement.CopyInCharge), and returns its node:
// uuid.Nil for none. A copy in charge that moves, or the first, has w's
// cluster-folders record written, naming it: with the copy in charge before as
// previous if that one started in charge, by the nodes' positions
// (startedInCharge), and the previous one the record names otherwise
// (records.NextClusterFolders). With no copy that can take charge, the record
// stays as it is, and the folders wait.
func (c *Core) pickCopyInCharge(w records.Workload, in placementInput, off uuid.UUID) (uuid.UUID, error) {
	if len(w.Cluster) == 0 {
		return uuid.Nil, nil
	}
	current, ok := in.clusterFolders[w.Name]
	copies := make([]uuid.UUID, len(in.copies))
	for i, n := range in.copies {
		copies[i] = n.ID
	}
	charge := placement.Charge{Folders: w.Cluster, Exclude: off, Positions: positionsOfContainer(w.Name, in.positions)}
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
	r, err := records.NextClusterFolders(w.Name, current, ok, inCharge, ok && startedInCharge(current, in.positions))
	if err != nil {
		return uuid.Nil, err
	}
	if err := c.Write(r.Key, r.Value); err != nil {
		return uuid.Nil, fmt.Errorf("daemon: write the cluster-folders record of %s: %w", w.Name, err)
	}
	return inCharge, nil
}

// startedInCharge reports whether the copy in charge r names started in
// charge of its Cluster folders, at r's generation, by positions, the
// latest each node reported, connected or not: some node's copy holds the
// log of that copy in charge of that generation, its own or another's,
// which takes that log only once the copy in charge opens. A removed
// node's reports are gone, as are those of one unheard since this node
// began leading, but the other copies' still say. One whose takeover
// waits, or was cut off, has no log of its own: it never opened as r's.
func startedInCharge(r records.ClusterFolders, positions map[uuid.UUID][]membership.MirrorPosition) bool {
	for _, ps := range positions {
		if slices.ContainsFunc(ps, func(p membership.MirrorPosition) bool {
			return p.Container == r.Name && p.Owner == r.Owner && p.Generation == r.Generation && p.LogNumber != 0
		}) {
			return true
		}
	}
	return false
}

// copyPositions returns how far the copies of Cluster folders on nodes, the
// leader-eligible ones, have come, by node: this node's as its services
// last said (servicesPositions), and a peer's as its latest heartbeat
// that found it in step reports them (membership.Peer.LastInStep), whether it
// is still connected or not. A peer never heard from so reports none.
func (c *Core) copyPositions(nodes []uuid.UUID) map[uuid.UUID][]membership.MirrorPosition {
	out := make(map[uuid.UUID][]membership.MirrorPosition, len(nodes))
	for _, id := range nodes {
		if id == c.id.ID {
			out[id] = c.servicesPositions()
		} else if p, heard := c.table.Peer(id); heard {
			_, out[id] = p.LastInStep()
		}
	}
	return out
}

// positionsOfContainer returns the positions, by node, of the copies of
// the Cluster folders of the container name, of all in positions.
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
func (f *clusterFoldersFeed) setPositions(positions []membership.MirrorPosition) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.positions = positions
}

// markAnswered notes that the feed asks the services, and that they
// answer now.
func (f *clusterFoldersFeed) markAnswered() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asking, f.answered = true, f.clock.Elapsed()
}

// stop forgets the positions and the last answer, as the feed ends.
func (f *clusterFoldersFeed) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.positions, f.asking, f.answered = nil, false, 0
}

// servicesSilentFor returns how long this node's services haven't answered its
// feed (clusterFoldersFeed's answered), in elapsed time, which a jump of the
// wall clock doesn't move, as its heartbeats carry it: 0 while the feed doesn't
// run. The clock is read under the lock, after any answer noted before, so the
// time is never negative.
func (c *Core) servicesSilentFor() time.Duration {
	c.clusterFeed.mu.Lock()
	defer c.clusterFeed.mu.Unlock()
	if !c.clusterFeed.asking {
		return 0
	}
	return c.clusterFeed.clock.Elapsed() - c.clusterFeed.answered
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
	c.clusterFeed.mu.Lock()
	defer c.clusterFeed.mu.Unlock()
	return slices.Clone(c.clusterFeed.positions)
}

// gone reports whether the cluster counts node id gone, as placement counts
// a copy in charge that loses charge: removed; its services silent for
// placement.MoveAfter (servicesSilent); or, for a peer, not heard from for
// placement.MoveAfter, since its latest heartbeat arrived that found it in
// step (lastInStep), or, if none has since this node became a member, since
// then. A connected node in step was heard from within membership.DownAfter,
// as this node always is by itself. A new copy in charge starts without the
// previous one's calls only then.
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
	return now.Sub(c.lastInStep(id, c.memberSince)) >= placement.MoveAfter
}
