package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/rank"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/transport"
)

// A worker is a member whose priority is NEVER (spec §7). It holds no store:
// it never replicates, merges, follows, leads, or runs housekeeping, and
// holds no wrap of the data key. Its member view is the member list that a
// leader-eligible node serves it (join.Server.Members), which it keeps in
// members.json, so that after a restart it checks its peers against it until
// the stream is back.

// memberCache is a worker's member list as members.json holds it. A save that
// fails is logged at Error, once until its error changes, and the save that
// works again at Info: meanwhile the worker runs on with its member view, and
// tries the save again with the next list (take), but would start again from
// the list last saved.
type memberCache struct {
	dir      string
	failures *failurelog.Log[struct{}]

	mu      sync.Mutex
	members []nodefiles.Member // as last saved, in order of UUID
}

func newMemberCache(dir string, members []nodefiles.Member, log *slog.Logger) *memberCache {
	return &memberCache{dir: dir, failures: failurelog.New[struct{}](log, slog.LevelError, ""), members: members}
}

// checkCached returns an error unless members, a worker's member list as
// members.json holds it, is one the worker can run with: each member has a
// UUID, which no other has, and is APPROVED or REMOVED; each APPROVED
// member has a valid priority, and its certificate key parses, as
// records.Check requires of its record (records.ParseCertKey), while a
// REMOVED member, whose record removal trims, may have neither (spec §5.5);
// and the list holds the worker itself.
func checkCached(self uuid.UUID, members []nodefiles.Member) error {
	seen := make(map[uuid.UUID]bool, len(members))
	for _, m := range members {
		switch {
		case m.ID == uuid.Nil:
			return errors.New("a member has the nil UUID")
		case seen[m.ID]:
			return fmt.Errorf("member %s is in it twice", m.ID)
		case m.State != pb.NodeState_NODE_STATE_APPROVED && m.State != pb.NodeState_NODE_STATE_REMOVED:
			return fmt.Errorf("member %s is %v, where only APPROVED and REMOVED members belong", m.ID, m.State)
		}
		if m.State == pb.NodeState_NODE_STATE_APPROVED {
			if _, _, err := rank.PriorityValue(m.Priority); err != nil {
				return fmt.Errorf("member %s: %w", m.ID, err)
			}
			if _, err := records.ParseCertKey(m.CertPublicKey); err != nil {
				return fmt.Errorf("member %s: cert_public_key: %w", m.ID, err)
			}
		}
		seen[m.ID] = true
	}
	if !seen[self] {
		return fmt.Errorf("it holds no entry for this node, %s", self)
	}
	return nil
}

// followMembers keeps a worker's member view in step with the member list,
// until ctx ends. It follows the Members stream of the leader, or, while it
// knows the address of no leader, of a connected peer that its member view
// ranks, which holds a store (membersSource), and takes in each list the
// stream sends (takeMembers). It moves to the leader whenever another node
// leads. A stream that ends is followed again, from the node chosen then, at
// the next membership.Interval; its error is logged at Warn when the errors
// from that peer start or change, and the next list from it at Info. It
// looks again when the table changes, and every membership.Interval.
//
// Two endings of a stream end followMembers with their error: a peer
// refusing this node as removed (transport.ErrRemoved), which ends the node,
// as renewCerts's does, and a list that ranks this node, which ends the run
// with its promotion (*roleChange). A node that has asked the cluster to
// remove it (Core.departing) follows none, and a stream that ends meanwhile,
// as its peers refuse it, is no failure.
func (c *Core) followMembers(ctx context.Context) error {
	tick := c.cfg.Clock.NewTicker(membership.Interval)
	defer tick.Stop()
	failures := failurelog.New[uuid.UUID](c.cfg.Log, slog.LevelWarn, "peer")
	var following *membersRun
	defer func() {
		if following != nil {
			following.stop()
		}
	}()
	resting := false // a stream ended since the last tick
	for {
		tableChanged := c.table.OnChange()
		want, addr, ok := c.membersSource()
		switch {
		case c.departing.Load():
			if following != nil {
				following.stop()
				following = nil
			}
		case ok:
			if following != nil && following.peer != want {
				following.stop()
				following = nil
			}
			if following == nil && !resting {
				following = c.followMembersOf(ctx, want, addr, failures)
			}
		}
		var ended <-chan struct{} // nil, which never fires, while following none
		if following != nil {
			ended = following.stoppedOnItsOwn()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ended:
			peer, err := following.peer, following.err
			following.stop()
			following = nil
			if errors.Is(err, transport.ErrRemoved) || errors.As(err, new(*roleChange)) {
				return err
			}
			if !errors.Is(err, errPromotion) && !c.departing.Load() {
				failures.Failed(peer, "following the member list of peer failed", err)
			}
			resting = true
		case <-tableChanged:
		case <-c.viewChanged:
		case <-tick.C():
			resting = false
		}
	}
}

// membersSource returns the node whose Members stream a worker follows: the
// leader, if this node knows its address, and otherwise the first connected
// peer that this node's member view ranks, which holds a store, and that is
// not behind the cluster's data level, whose address the table knows. ok is
// false when there is none.
func (c *Core) membersSource() (peer uuid.UUID, addr string, ok bool) {
	if leader, addr, ok := c.LeaderAddr(); ok && addr != "" {
		return leader, addr, true
	}
	for _, p := range c.table.Connected() {
		if !p.Ranked || p.Behind {
			continue
		}
		if addr, ok := c.addressOf(p.From); ok {
			return p.From, addr, true
		}
	}
	return uuid.Nil, "", false
}

// membersRun is a worker following the member list of one peer. It stops on
// its own as the stream ends, with the stream's error (workRun); once it is
// stopped, or its context ends, it takes in no list more.
type membersRun struct {
	peer uuid.UUID
	*workRun
}

// followMembersOf follows the Members stream of peer, at addr, in a
// goroutine of its own, until ctx ends, the run is stopped, or the stream
// ends. It logs to failures that following peer works again, with the first
// list after a failure, which followMembers logs.
func (c *Core) followMembersOf(ctx context.Context, peer uuid.UUID, addr string, failures *failurelog.Log[uuid.UUID]) *membersRun {
	return &membersRun{peer: peer, workRun: startWorkRun(ctx, "following the member list of node "+peer.String(), func(ctx context.Context) error {
		return join.FollowMembers(ctx, c.id.ID, peer, c.peerClient(addr), func(list join.MemberList) error {
			failures.Recovered(peer, "following the member list of peer works again")
			return c.takeMembers(list)
		})
	})}
}

// takeMembers makes list, a member list just received, this worker's member
// view: the Table forgets every node that left the list, and members.json is
// saved, with the members alone. The containers of its workload records that
// its assignment records give this node, with the value IDs of the secrets
// they name, become the reconciler's list, which a worker has none of until
// its first member list since it started (spec §6.4, step 1); its erase
// records the folders it deletes, and its share records where the shares of
// their Network folders are, and which it serves (setWorkloads). A list that
// ranks this node calls for its promotion to leader-eligible (spec §12, "Role
// changes"): takeMembers makes ready the files of a node that holds a store
// (promote), and returns the *roleChange that ends the run, which Run
// completes. A promotion that fails is an error, wrapping errPromotion,
// logged at Error: it ends the stream, which followMembers follows again at
// the next membership.Interval, and so tries the promotion again.
//
// A list from a cluster above this build's data level is refused before any
// of it is taken in (setLevel).
func (c *Core) takeMembers(list join.MemberList) error {
	if err := c.setLevel(list.DataLevel); err != nil {
		return err
	}
	l, err := listedWorkloads(list)
	if err != nil {
		return err
	}
	for _, id := range c.view.set(list.Members) {
		c.table.Forget(id)
	}
	c.announceViewChange()
	c.cached.take(list.Members)
	c.setPorts(list.Settings)
	c.setWorkloads(l)
	priority, ranked := c.view.own()
	if !ranked {
		return nil
	}
	change, err := c.promote(list, priority)
	if err != nil {
		c.promotions.Failed(struct{}{}, "promoting this worker to leader-eligible failed: it runs on as a worker, and tries again", err)
		return fmt.Errorf("%w: %w", errPromotion, err)
	}
	c.promotions.Recovered(struct{}{}, "promoting this worker to leader-eligible works again")
	return change
}

// take saves members, a new member list, as members.json, unless it holds
// that already.
func (m *memberCache) take(members []nodefiles.Member) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if slices.EqualFunc(members, m.members, sameMember) {
		return
	}
	if err := nodefiles.SaveMembers(m.dir, members); err != nil {
		m.failures.Failed(struct{}{}, "saving this worker's member list failed: it runs on, and would start again from the list last saved", err)
		return
	}
	m.failures.Recovered(struct{}{}, "saving this worker's member list works again")
	m.members = members
}

// sameMember reports whether a and b say the same of a member.
func sameMember(a, b nodefiles.Member) bool {
	return a.ID == b.ID && a.Name == b.Name && slices.Equal(a.CertPublicKey, b.CertPublicKey) && a.State == b.State && a.Priority == b.Priority
}

// workerPeerService is PeerService as a worker serves it: it answers
// heartbeats, and refuses RenewCert, Leave, MoveClusterFoldersOff and
// IssueSetupCode, as a node that does not lead, naming the leader
// (join.Server), and KeepLog; and sends the logs of its containers
// (peerLogs). It holds no store, so it refuses the calls that carry store
// records, Members and SecretValue, with FailedPrecondition. It builds
// images (peerBuilds), as a worker may be a build machine, and lists, deletes
// and downloads its images (peerImages), and installs a release (peerUpdates).
type workerPeerService struct {
	peerLogs
	peerBuilds
	peerImages
	peerUpdates
	id     uuid.UUID
	runner *membership.Runner
	joins  *join.Server
}

var _ pbconnect.PeerServiceHandler = workerPeerService{}

func (w workerPeerService) Heartbeat(ctx context.Context, req *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
	return w.runner.ServeHeartbeat(ctx, req)
}

func (w workerPeerService) RenewCert(ctx context.Context, req *pb.RenewCertRequest) (*pb.RenewCertResponse, error) {
	return w.joins.RenewCert(ctx, req)
}

func (w workerPeerService) Merge(context.Context, *pb.MergeRequest) (*pb.MergeResponse, error) {
	return nil, w.holdsNoStore("Merge")
}

func (w workerPeerService) PushRecords(context.Context, *pb.PushRecordsRequest) (*pb.PushRecordsResponse, error) {
	return nil, w.holdsNoStore("PushRecords")
}

func (w workerPeerService) Replicate(context.Context, *pb.ReplicateRequest, pbconnect.PeerServiceReplicateServerStream) error {
	return w.holdsNoStore("Replicate")
}

func (w workerPeerService) Members(context.Context, *pb.MembersRequest, pbconnect.PeerServiceMembersServerStream) error {
	return w.holdsNoStore("Members")
}

func (w workerPeerService) SecretValue(context.Context, *pb.SecretValueRequest) (*pb.SecretValueResponse, error) {
	return nil, w.holdsNoStore("SecretValue")
}

// GitSSH refuses a git connection another node passes on: a worker keeps no
// copy of the recipes.
func (w workerPeerService) GitSSH(context.Context, pbconnect.PeerServiceGitSSHServerStream) error {
	return connect.NewError(connect.CodeUnavailable, "daemon: this node is a worker, which keeps no recipes")
}

// RecipePushed refuses: a worker never leads, and builds nothing on its own.
func (w workerPeerService) RecipePushed(context.Context, *pb.RecipePushedRequest) (*pb.RecipePushedResponse, error) {
	return nil, w.holdsNoStore("RecipePushed")
}

func (w workerPeerService) Leave(ctx context.Context, req *pb.LeaveRequest) (*pb.LeaveResponse, error) {
	return w.joins.Leave(ctx, req)
}

func (w workerPeerService) MoveClusterFoldersOff(ctx context.Context, req *pb.MoveClusterFoldersOffRequest) (*pb.MoveClusterFoldersOffResponse, error) {
	return w.joins.MoveClusterFoldersOff(ctx, req)
}

func (w workerPeerService) IssueSetupCode(ctx context.Context, req *pb.IssueSetupCodeRequest) (*pb.IssueSetupCodeResponse, error) {
	return w.joins.IssueSetupCode(ctx, req)
}

// holdsNoStore is a worker's refusal of call, which needs a store.
func (w workerPeerService) holdsNoStore(call string) error {
	return connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("daemon: %s: node %s is a worker, which holds no store", call, w.id))
}
