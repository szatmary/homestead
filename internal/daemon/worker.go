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
// members.json, with the last known address of each member, so that after a
// restart it checks its peers against it until the stream is back.

// memberCache is a worker's member list as members.json holds it, with the
// last known address of each member. A save that fails is logged at Error,
// once until its error changes, and the save that works again at Info:
// meanwhile the worker runs on with its member view, and tries the save
// again at each look (take, readdress), but would start again from the list
// last saved.
type memberCache struct {
	dir      string
	failures *failureLog[struct{}]

	mu      sync.Mutex
	members []nodefiles.Member // as last saved, in order of UUID
}

func newMemberCache(dir string, members []nodefiles.Member, log *slog.Logger) *memberCache {
	return &memberCache{dir: dir, failures: newFailureLog[struct{}](log, slog.LevelError, ""), members: members}
}

// checkCached returns an error unless members, a worker's member list as
// members.json holds it, is one the worker can run with: each member has a
// UUID, which no other has, is APPROVED or REMOVED, with a valid priority,
// and has a node address as its last known address, or none; each APPROVED
// member's certificate key parses, as records.Check requires of its record
// (records.ParseCertKey); and the list holds the worker itself.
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
		if _, _, err := rank.PriorityValue(m.Priority); err != nil {
			return fmt.Errorf("member %s: %w", m.ID, err)
		}
		if m.State == pb.NodeState_NODE_STATE_APPROVED {
			if _, err := records.ParseCertKey(m.CertPublicKey); err != nil {
				return fmt.Errorf("member %s: cert_public_key: %w", m.ID, err)
			}
		}
		if m.Addr != "" {
			if _, err := transport.ParseNodeAddr(m.Addr); err != nil {
				return fmt.Errorf("member %s: %w", m.ID, err)
			}
		}
		seen[m.ID] = true
	}
	if !seen[self] {
		return fmt.Errorf("it holds no entry for this node, %s", self)
	}
	return nil
}

// lastKnownAddrs returns the last known address of every approved member of
// members but self that has one.
func lastKnownAddrs(self uuid.UUID, members []nodefiles.Member) []membership.PeerAddr {
	var addrs []membership.PeerAddr
	for _, m := range members {
		if m.ID != self && m.State == pb.NodeState_NODE_STATE_APPROVED && m.Addr != "" {
			addrs = append(addrs, membership.PeerAddr{ID: m.ID, Addr: m.Addr})
		}
	}
	return addrs
}

// followMembers keeps a worker's member view in step with the member list,
// until ctx ends. It follows the Members stream of the leader, or, while it
// knows the address of no leader, of a connected peer that its member view
// ranks, which holds a store (membersSource), and takes in each list the
// stream sends (takeMembers). It moves to the leader whenever another node
// leads. A stream that ends is followed again, from the node chosen then, at
// the next membership.Interval; its error is logged at Warn when the errors
// from that peer start or change, and the next list from it at Info. It
// saves members.json whenever the table knows a new address for a member,
// looking when the table or the member view changes and every
// membership.Interval.
//
// Two endings of a stream end followMembers with their error: a peer
// refusing this node as removed (transport.ErrRemoved), which ends the node,
// as renewCerts's does, and a list that ranks this node, which ends the run
// with its promotion (*roleChange).
func (c *Core) followMembers(ctx context.Context) error {
	tick := c.cfg.Clock.NewTicker(membership.Interval)
	defer tick.Stop()
	failures := newFailureLog[uuid.UUID](c.cfg.Log, slog.LevelWarn, "peer")
	var following *membersRun
	defer func() {
		if following != nil {
			following.stop()
		}
	}()
	resting := false // a stream ended since the last tick
	for {
		tableChanged := c.table.OnChange()
		if want, addr, ok := c.membersSource(); ok {
			if following != nil && following.peer != want {
				following.stop()
				following = nil
			}
			if following == nil && !resting {
				following = c.followMembersOf(ctx, want, addr, failures)
			}
		}
		c.cached.readdress(c.table.KnownAddrs())
		var ended <-chan struct{} // nil, which never fires, while following none
		if following != nil {
			ended = following.done
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ended:
			if errors.Is(following.err, transport.ErrRemoved) || errors.As(following.err, new(*roleChange)) {
				return following.err
			}
			following, resting = nil, true
		case <-tableChanged:
		case <-c.viewChanged:
		case <-tick.C():
			resting = false
		}
	}
}

// membersSource returns the node whose Members stream a worker follows: the
// leader, if this node knows its address, and otherwise the first connected
// peer that this node's member view ranks, which holds a store, whose
// address the table knows. ok is false when there is none.
func (c *Core) membersSource() (peer uuid.UUID, addr string, ok bool) {
	if leader, addr, ok := c.LeaderAddr(); ok && addr != "" {
		return leader, addr, true
	}
	for _, p := range c.table.Connected() {
		if !p.Ranked {
			continue
		}
		if addr, ok := c.addressOf(p.From); ok {
			return p.From, addr, true
		}
	}
	return uuid.Nil, "", false
}

// membersRun is a worker following the member list of one peer.
type membersRun struct {
	peer   uuid.UUID
	cancel context.CancelFunc
	done   chan struct{} // closed once the run has ended, and takes in no list more
	err    error         // the error the run ended with, set before done closes
}

// stop ends the run, and waits for it to end.
func (r *membersRun) stop() {
	r.cancel()
	<-r.done
}

// followMembersOf follows the Members stream of peer, at addr, in a
// goroutine of its own, until ctx ends, the run is stopped, or the stream
// ends, and keeps in the run the error it ended with. It logs to failures
// any such error but those that end followMembers, and a failed promotion,
// which takeMembers logs.
func (c *Core) followMembersOf(ctx context.Context, peer uuid.UUID, addr string, failures *failureLog[uuid.UUID]) *membersRun {
	ctx, cancel := context.WithCancel(ctx)
	r := &membersRun{peer: peer, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(r.done)
		r.err = join.FollowMembers(ctx, c.id.ID, peer, c.peerClient(addr), func(list join.MemberList) error {
			failures.recovered(peer, "following the member list of peer works again")
			return c.takeMembers(list)
		})
		if r.err != nil && !errors.Is(r.err, transport.ErrRemoved) && !errors.As(r.err, new(*roleChange)) && !errors.Is(r.err, errPromotion) {
			failures.failed(peer, "following the member list of peer failed", r.err)
		}
	}()
	return r
}

// takeMembers makes list, a member list just received, this worker's member
// view: the Table forgets every node that left the list, and members.json is
// saved, with the last known address of each member. A list that ranks this
// node calls for its promotion to leader-eligible (spec §12, "Role
// changes"): takeMembers makes ready the files of a node that holds a store
// (promote), and returns the *roleChange that ends the run, which Run
// completes. A promotion that fails is an error, wrapping errPromotion,
// logged at Error: it ends the stream, which followMembers follows again at
// the next membership.Interval, and so tries the promotion again.
func (c *Core) takeMembers(list join.MemberList) error {
	for _, id := range c.view.set(list.Members) {
		c.table.Forget(id)
	}
	c.announceViewChange()
	c.cached.take(list.Members, c.table.KnownAddrs())
	priority, ranked := c.view.own()
	if !ranked {
		return nil
	}
	change, err := c.promote(list, priority)
	if err != nil {
		c.promotions.failed(struct{}{}, "promoting this worker to leader-eligible failed: it runs on as a worker, and tries again", err)
		return fmt.Errorf("%w: %w", errPromotion, err)
	}
	c.promotions.recovered(struct{}{}, "promoting this worker to leader-eligible works again")
	return change
}

// take saves members, a new member list, as members.json, with each member
// at the address addrs, the table's, gives it, or at its last known address
// if addrs gives none.
func (m *memberCache) take(members []nodefiles.Member, addrs []membership.PeerAddr) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saveLocked(members, addrs)
}

// readdress saves the list held again, as take does, if addrs gives a member
// a new address.
func (m *memberCache) readdress(addrs []membership.PeerAddr) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saveLocked(m.members, addrs)
}

// saveLocked saves members, with the addresses addrs gives, unless members.json
// holds that already. m.mu must be held.
func (m *memberCache) saveLocked(members []nodefiles.Member, addrs []membership.PeerAddr) {
	next := addressed(members, m.members, addrs)
	if slices.EqualFunc(next, m.members, sameMember) {
		return
	}
	if err := nodefiles.SaveMembers(m.dir, next); err != nil {
		m.failures.failed(struct{}{}, "saving this worker's member list failed: it runs on, and would start again from the list last saved", err)
		return
	}
	m.failures.recovered(struct{}{}, "saving this worker's member list works again")
	m.members = next
}

// addressed returns members, a member list, with each member at the address
// addrs, a table's, gives it, or at the address held, a list before it, gives
// it if addrs gives none.
func addressed(members, held []nodefiles.Member, addrs []membership.PeerAddr) []nodefiles.Member {
	known := make(map[uuid.UUID]string, len(held)+len(addrs))
	for _, m := range held {
		known[m.ID] = m.Addr
	}
	for _, p := range addrs {
		known[p.ID] = p.Addr
	}
	next := slices.Clone(members)
	for i := range next {
		next[i].Addr = known[next[i].ID]
	}
	return next
}

// sameMember reports whether a and b say the same of a member.
func sameMember(a, b nodefiles.Member) bool {
	return a.ID == b.ID && a.Name == b.Name && slices.Equal(a.CertPublicKey, b.CertPublicKey) && a.State == b.State && a.Priority == b.Priority && a.Addr == b.Addr
}

// workerPeerService is PeerService as a worker serves it: it answers
// heartbeats, and refuses RenewCert, Leave and IssueSetupCode, as a node that
// does not lead, naming the leader (join.Server). It holds no store, so it
// refuses the calls that carry store records, and Members, with
// FailedPrecondition.
type workerPeerService struct {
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

func (w workerPeerService) Leave(ctx context.Context, req *pb.LeaveRequest) (*pb.LeaveResponse, error) {
	return w.joins.Leave(ctx, req)
}

func (w workerPeerService) IssueSetupCode(ctx context.Context, req *pb.IssueSetupCodeRequest) (*pb.IssueSetupCodeResponse, error) {
	return w.joins.IssueSetupCode(ctx, req)
}

// holdsNoStore is a worker's refusal of call, which needs a store.
func (w workerPeerService) holdsNoStore(call string) error {
	return connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("daemon: %s: node %s is a worker, which holds no store", call, w.id))
}
