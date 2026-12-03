package membership

import (
	"bytes"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/rank"
	"github.com/szatmary/homestead/internal/transport"
)

// Peer is what this node knows about a peer from its latest heartbeat.
type Peer struct {
	Heartbeat
	// LastSeen is this node's wall-clock time when the heartbeat arrived.
	LastSeen time.Time
	// Skewed says the pair's clocks are too far apart to share records:
	// the heartbeat says the peer is Resyncing, its Wall was more than
	// SkewLimit from LastSeen, or MarkSkewed marked the peer since.
	Skewed bool
}

// state is what OnChange reports changes of for a connected peer.
type state struct {
	rank     rank.Rank
	ranked   bool
	eligible bool
	leader   uuid.UUID
	skewed   bool
}

func (p Peer) state() state {
	return state{rank: p.Rank, ranked: p.Ranked, eligible: p.Eligible, leader: p.Leader, skewed: p.Skewed}
}

// clone returns p with slices of its own.
func (p Peer) clone() Peer {
	p.Peers = slices.Clone(p.Peers)
	p.Usage.Disks = slices.Clone(p.Usage.Disks)
	return p
}

// Self is this node's part in leader choice.
type Self struct {
	Rank     rank.Rank
	Ranked   bool
	Eligible bool
}

// Table is what this node knows about its peers: each one's latest heartbeat,
// when it arrived, and the address to call it at. A peer may be known only by
// an address hint, with no heartbeat yet, or only from its inbound
// heartbeats, with no address. The table never holds this node itself, nor
// a node it has forgotten.
//
// A Table is safe for concurrent use.
type Table struct {
	self     uuid.UUID
	clock    clock.Clock
	isMember func(uuid.UUID) bool

	mu        sync.Mutex
	peers     map[uuid.UUID]*entry
	forgotten map[uuid.UUID]bool // every node Forget was called for
	changed   signal             // see OnChange
	addrs     signal             // fires when KnownAddrs changes
}

// entry is one peer in the table.
type entry struct {
	addr string // "" while no address is known
	// answered is when a reply last came from this node's own call to addr;
	// zero if none has since addr was set.
	answered time.Time
	seen     bool // a heartbeat has arrived, and peer holds the latest
	peer     Peer
	// up says OnChange last reported the peer connected: Observe sets it,
	// and sweep clears it, firing OnChange, once the peer is down.
	up bool
}

// connected reports whether the peer was heard from within DownAfter of now,
// in either direction.
func (e *entry) connected(now time.Time) bool {
	return e.seen && now.Sub(e.peer.LastSeen) <= DownAfter
}

// storePeer reports whether the peer is one this node keeps its store in
// step with now: connected, ranked, and not skewed.
func (e *entry) storePeer(now time.Time) bool {
	return e.connected(now) && e.peer.Ranked && !e.peer.Skewed
}

// answers reports whether this node's own calls to the peer's address were
// answered within DownAfter of now.
func (e *entry) answers(now time.Time) bool {
	return !e.answered.IsZero() && now.Sub(e.answered) <= DownAfter
}

// NewTable returns an empty table for node self, whose clock is c. isMember
// reports whether the member list approves a node; the table keeps address
// hints for members only.
func NewTable(self uuid.UUID, c clock.Clock, isMember func(uuid.UUID) bool) *Table {
	return &Table{
		self:      self,
		clock:     c,
		isMember:  isMember,
		peers:     map[uuid.UUID]*entry{},
		forgotten: map[uuid.UUID]bool{},
		changed:   newSignal(),
		addrs:     newSignal(),
	}
}

// Observe records a heartbeat that arrived from its sender now: LastSeen is
// now, and the peer is Skewed if hb says it is Resyncing, or if hb.Wall is
// more than SkewLimit from now.
// Each of hb.Peers is then an address hint, as for Hint. Observe takes the
// sender as the transport proved it, so the member list is not consulted for
// it. The table keeps hb's slices; the caller must not change them afterwards.
// A heartbeat from a node the table has forgotten is ignored whole, peer list
// and all: it was under way when the node was removed.
//
// A heartbeat that breaks the rules decoding enforces, or that comes from this
// node itself, is a programming error, and Observe panics.
func (t *Table) Observe(hb Heartbeat) { t.observe(hb, "") }

// observeReply is Observe for hb, the verified reply to this node's call to
// addr. If addr is still the peer's address, the reply shows that this node's
// own calls to it work, which keeps a hint from replacing it.
func (t *Table) observeReply(hb Heartbeat, addr string) { t.observe(hb, addr) }

// observe records hb. calledAddr is the address this node called, when hb is
// the reply, and "" when hb called in.
func (t *Table) observe(hb Heartbeat, calledAddr string) {
	if err := hb.check(); err != nil {
		panic("membership: Observe: " + err.Error())
	}
	if hb.From == t.self {
		panic("membership: Observe: a heartbeat from this node itself, " + t.self.String())
	}
	hints := t.admissible(hb.Peers)

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.forgotten[hb.From] {
		return
	}
	now := t.clock.Now()
	e := t.peers[hb.From]
	if e == nil {
		e = &entry{}
		t.peers[hb.From] = e
	}
	wasConnected, before := e.connected(now), e.peer.state()
	e.peer = Peer{Heartbeat: hb, LastSeen: now, Skewed: hb.Resyncing || hb.Wall.Sub(now).Abs() > SkewLimit}
	e.seen, e.up = true, true
	if calledAddr != "" && calledAddr == e.addr {
		e.answered = now
	}
	if !wasConnected || e.peer.state() != before {
		t.changed.fire()
	}
	for _, p := range hints {
		t.hint(p, now)
	}
}

// Hint records that node p.ID may be reached at p.Addr, as discovery, the
// cached member list, a join, or a peer's heartbeat says. A hint for this
// node itself, for a node that is not a member, or for a node the table has
// forgotten, is ignored, so gossip cannot bring back a removed node. A known node's address is replaced unless
// this node's own calls to it were answered within DownAfter: a working
// connection is never disturbed by gossip, and a node that moved gets the
// fresh hint even while it keeps calling in from its new address.
// The table keeps the address in canonical form. An address that is not a
// node address, as transport.ParseNodeAddr defines it, is an error, and the
// hint is not kept.
func (t *Table) Hint(p PeerAddr) error {
	addr, err := transport.ParseNodeAddr(p.Addr)
	if err != nil {
		return fmt.Errorf("membership: address hint for node %s: %w", p.ID, err)
	}
	p.Addr = addr
	hints := t.admissible([]PeerAddr{p})

	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock.Now()
	for _, p := range hints {
		t.hint(p, now)
	}
	return nil
}

// admissible returns the hints the table may keep: those for members other
// than this node. It consults the member list without holding the table's
// lock.
func (t *Table) admissible(hints []PeerAddr) []PeerAddr {
	var kept []PeerAddr
	for _, p := range hints {
		if p.ID != t.self && t.isMember(p.ID) {
			kept = append(kept, p)
		}
	}
	return kept
}

// hint applies an admissible address hint, unless the table has forgotten
// the node since admissible consulted the member list. t.mu must be held.
func (t *Table) hint(p PeerAddr, now time.Time) {
	e := t.peers[p.ID]
	switch {
	case t.forgotten[p.ID]:
		return
	case e == nil:
		t.peers[p.ID] = &entry{addr: p.Addr}
	case e.addr == p.Addr:
		return
	case e.answers(now):
		return
	default:
		e.addr, e.answered = p.Addr, time.Time{}
	}
	t.addrs.fire()
}

// Connected returns the peers heard from within DownAfter, inclusive, in
// order of UUID.
func (t *Table) Connected() []Peer {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock.Now()
	var out []Peer
	for _, e := range t.peers {
		if e.connected(now) {
			out = append(out, e.peer.clone())
		}
	}
	slices.SortFunc(out, func(x, y Peer) int { return bytes.Compare(x.From[:], y.From[:]) })
	return out
}

// Peer returns what the table knows about node id from its latest heartbeat,
// whether or not it is still connected. ok is false for a node that the table
// has no heartbeat from.
func (t *Table) Peer(id uuid.UUID) (p Peer, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.peers[id]
	if e == nil || !e.seen {
		return Peer{}, false
	}
	return e.peer.clone(), true
}

// Forget removes node id and its address from the table, as when it is
// removed from the cluster, and the table never holds id again: a hint for
// it, or a heartbeat from it, that was under way at its removal is ignored.
func (t *Table) Forget(id uuid.UUID) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.forgotten[id] = true
	e := t.peers[id]
	if e == nil {
		return
	}
	delete(t.peers, id)
	t.changed.fire()
	if e.addr != "" {
		t.addrs.fire()
	}
}

// MarkSkewed marks node id skewed, as when a stamp from it is too far in the
// future (hlc.ErrFuture). It is the backstop for a node that does not yet say
// it is Resyncing: the mark holds until its next heartbeat, which decides skew
// again, as Observe does. A node the table has no heartbeat from is left
// alone: its first heartbeat decides.
func (t *Table) MarkSkewed(id uuid.UUID) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.peers[id]
	if e == nil || !e.seen || e.peer.Skewed {
		return
	}
	e.peer.Skewed = true
	t.changed.fire()
}

// KnownAddrs returns the address of every peer that has one, in order of
// UUID.
func (t *Table) KnownAddrs() []PeerAddr {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []PeerAddr
	for id, e := range t.peers {
		if e.addr != "" {
			out = append(out, PeerAddr{ID: id, Addr: e.addr})
		}
	}
	slices.SortFunc(out, func(x, y PeerAddr) int { return bytes.Compare(x.ID[:], y.ID[:]) })
	return out
}

// OnChange returns a channel that is closed at the table's next change. A
// change is anything that alters which peers are connected, or a connected
// peer's Rank, Ranked, Eligible, Leader, or Skewed, and Forget and MarkSkewed.
// A heartbeat that changes only Wall, Usage, LastSeen, or Peers is no change.
//
// A peer goes down by the passing of time, which nothing announces: the
// Runner sweeps the table every Interval, and a peer down by then fires
// OnChange. Connected is exact at any moment.
func (t *Table) OnChange() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.changed.wait()
}

// addrsChanged returns a channel that is closed when KnownAddrs next changes.
func (t *Table) addrsChanged() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.addrs.wait()
}

// sweep fires OnChange if a peer has gone down since OnChange last reported
// it connected.
func (t *Table) sweep() {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock.Now()
	down := false
	for _, e := range t.peers {
		if e.up && !e.connected(now) {
			e.up = false
			down = true
		}
	}
	if down {
		t.changed.fire()
	}
}

// StorePeers returns the peers this node keeps its store in step with, in
// order of UUID: the connected peers that are ranked and not skewed. These
// are the storePeers of Eligibility.Eligible.
func (t *Table) StorePeers() []uuid.UUID {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock.Now()
	var out []uuid.UUID
	for id, e := range t.peers {
		if e.storePeer(now) {
			out = append(out, id)
		}
	}
	slices.SortFunc(out, func(x, y uuid.UUID) int { return bytes.Compare(x[:], y[:]) })
	return out
}

// Leader returns the node that should lead: the lowest Rank among this node,
// if it is ranked and eligible, and the connected peers that are ranked, say
// they are eligible, and are not skewed. ok is false when there is none.
// A self whose rank is another node's is a programming error, and Leader
// panics.
func (t *Table) Leader(self Self) (id uuid.UUID, ok bool) {
	if self.Ranked && self.Rank.ID != t.self {
		panic(fmt.Sprintf("membership: Leader: this node is %s, but its rank is node %s's", t.self, self.Rank.ID))
	}
	var candidates []rank.Rank
	if self.Ranked && self.Eligible {
		candidates = append(candidates, self.Rank)
	}
	t.mu.Lock()
	now := t.clock.Now()
	for _, e := range t.peers {
		if e.storePeer(now) && e.peer.Eligible {
			candidates = append(candidates, e.peer.Rank)
		}
	}
	t.mu.Unlock()
	if len(candidates) == 0 {
		return uuid.Nil, false
	}
	return slices.MinFunc(candidates, compareRanks).ID, true
}

// compareRanks orders ranks best first.
func compareRanks(x, y rank.Rank) int {
	switch {
	case x.Less(y):
		return -1
	case y.Less(x):
		return 1
	}
	return 0
}

// signal is a broadcast to any number of waiters: the channel that wait
// returns is closed at the next fire, and replaced. The owner serializes
// calls.
type signal struct{ ch chan struct{} }

func newSignal() signal { return signal{ch: make(chan struct{})} }

func (s *signal) wait() <-chan struct{} { return s.ch }

func (s *signal) fire() {
	close(s.ch)
	s.ch = make(chan struct{})
}
