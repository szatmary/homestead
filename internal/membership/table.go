package membership

import (
	"bytes"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/rank"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/transport"
)

// Peer is what this node knows about a peer: its latest heartbeat, and its
// rank as this node's member view gave it during the call that returned the
// Peer.
type Peer struct {
	Heartbeat
	// LastSeen is this node's wall-clock time when the heartbeat arrived.
	LastSeen time.Time
	// Skewed says the pair's clocks are too far apart to share records:
	// the heartbeat says the peer is Resyncing, its Wall was more than
	// skewLimit from LastSeen, or MarkSkewed marked the peer since.
	Skewed bool
	// Behind says the peer's build is below the cluster's data level
	// (SetClusterLevel), or the one the table presumes (PresumeLevel), so
	// it can't take the cluster's records.
	Behind bool
	// inStep is of a peer that is Behind: the latest of its heartbeats that
	// arrived while it wasn't (LastInStep).
	inStep sighting
	// Rank is the peer's rank when Ranked, and the zero Rank otherwise:
	// rank.New of the priority that the member view records for the peer,
	// the Tier of its heartbeat, and its UUID. A peer that the member view
	// does not approve, or records as a worker (NEVER), is not ranked, and
	// what its heartbeat says of Eligible counts for nothing.
	Rank   rank.Rank
	Ranked bool
}

// sighting is what LastInStep returns of a heartbeat: when it arrived, and the
// Mirrors it carried.
type sighting struct {
	at      time.Time
	mirrors []MirrorPosition
}

// OutOfStep reports whether p is Ranked and Behind: it holds a store, but
// neither follows the cluster's leader nor exchanges records with the
// cluster, as if the network were split between them, though its heartbeats
// arrive. A worker holds no store, and is never out of step.
func (p Peer) OutOfStep() bool { return p.Ranked && p.Behind }

// LastInStep returns when p's latest heartbeat arrived, and the Mirrors it
// carried, or, while p is OutOfStep, those of the latest that arrived before
// it was: the zero time if there is none.
func (p Peer) LastInStep() (at time.Time, mirrors []MirrorPosition) {
	if p.OutOfStep() {
		return p.inStep.at, p.inStep.mirrors
	}
	return p.LastSeen, p.Mirrors
}

// ServicesSilent returns how long p's services have gone without answering
// their daemon, as this node knows at now: as p's latest heartbeat said,
// plus the time since that heartbeat arrived, if it said they were silent
// at all; 0 if it didn't.
func (p Peer) ServicesSilent(now time.Time) time.Duration {
	if p.ServicesSilentFor == 0 {
		return 0
	}
	return p.ServicesSilentFor + now.Sub(p.LastSeen)
}

// storePeer reports whether p, a connected peer, is one this node keeps its
// store in step with: ranked, and neither skewed nor behind.
func (p Peer) storePeer() bool { return p.Ranked && !p.Skewed && !p.Behind }

// state is what OnChange reports changes of for a connected peer: the parts
// of its heartbeat that leader choice uses.
type state struct {
	tier     int
	eligible bool
	leader   uuid.UUID
	skewed   bool
	level    uint32
}

// Table is what this node knows about its peers: each one's latest heartbeat,
// when it arrived, and the address to call it at. A peer may be known only by
// an address hint, with no heartbeat yet, or only from its inbound
// heartbeats, with no address. The table never holds this node itself, nor
// a node it has forgotten.
//
// A Table is safe for concurrent use.
type Table struct {
	self    uuid.UUID
	clock   clock.Clock
	member  func(uuid.UUID) (pb.Priority, bool)
	history *nodeinfo.History // see NewTable

	mu        sync.Mutex
	peers     map[uuid.UUID]*entry
	forgotten map[uuid.UUID]bool // every node Forget was called for
	level     uint32             // the cluster's data level (SetClusterLevel)
	// presumed is a data level the cluster may be at (PresumeLevel), 0 for
	// none, until presumedUntil, which is zero while the Runner doesn't run.
	presumed      uint32
	presumedUntil time.Time
	changed       signal // see OnChange
	addrs         signal // fires when KnownAddrs changes
}

// entry is one peer in the table.
type entry struct {
	addr string // "" while no address is known
	// answered is when a reply last came from this node's own call to addr;
	// zero if none has since addr was set.
	answered time.Time
	// seen says a heartbeat has arrived. hb is the latest, lastSeen is when
	// it arrived, and skewed is as Peer.Skewed.
	seen     bool
	hb       Heartbeat
	lastSeen time.Time
	skewed   bool
	inStep   sighting // as Peer.inStep, but kept for every peer
	// up says OnChange last reported the peer connected: Observe sets it,
	// and sweep clears it, firing OnChange, once the peer is down.
	up bool
}

// connected reports whether the peer was heard from within DownAfter of now,
// in either direction.
func (e *entry) connected(now time.Time) bool {
	return e.seen && now.Sub(e.lastSeen) <= DownAfter
}

// answers reports whether this node's own calls to the peer's address were
// answered within DownAfter of now.
func (e *entry) answers(now time.Time) bool {
	return !e.answered.IsZero() && now.Sub(e.answered) <= DownAfter
}

// state returns what OnChange watches of e's peer.
func (e *entry) state() state {
	return state{tier: e.hb.Tier, eligible: e.hb.Eligible, leader: e.hb.Leader, skewed: e.skewed, level: e.hb.DataLevel}
}

// behind reports whether e's peer is behind level, the cluster's data level.
func (e *entry) behind(level uint32) bool { return e.seen && e.hb.DataLevel < level }

// peer returns what e knows of its peer in a cluster at data level level,
// with slices of its own and with no rank: withRank adds it.
func (e *entry) peer(level uint32) Peer {
	hb := e.hb
	hb.Peers = slices.Clone(hb.Peers)
	hb.SkewedPeers = slices.Clone(hb.SkewedPeers)
	hb.Usage = hb.Usage.Clone()
	hb.Checks = slices.Clone(hb.Checks)
	hb.Workloads = slices.Clone(hb.Workloads)
	hb.Devices = slices.Clone(hb.Devices)
	hb.Shares = slices.Clone(hb.Shares)
	hb.Mirrors = slices.Clone(hb.Mirrors)
	p := Peer{Heartbeat: hb, LastSeen: e.lastSeen, Skewed: e.skewed, Behind: e.behind(level)}
	if p.Behind {
		p.inStep = sighting{at: e.inStep.at, mirrors: slices.Clone(e.inStep.mirrors)}
	}
	return p
}

// NewTable returns an empty table for node self, whose clock is c. member is
// this node's member view: for node id, it returns the priority recorded for
// id, and ok true, if and only if id is an approved member. The table keeps
// address hints for members only, and ranks a peer by member's answer each
// time it is asked (Leader, StorePeers, Connected, Peer), never by what the
// peer says. member is called from several goroutines at once, never while
// the table holds its lock. Each heartbeat the table records adds its usage
// sample to history (Observe), and Forget drops the samples of a peer.
func NewTable(self uuid.UUID, c clock.Clock, member func(id uuid.UUID) (p pb.Priority, ok bool), history *nodeinfo.History) *Table {
	return &Table{
		self:      self,
		clock:     c,
		member:    member,
		history:   history,
		peers:     map[uuid.UUID]*entry{},
		forgotten: map[uuid.UUID]bool{},
		changed:   newSignal(),
		addrs:     newSignal(),
	}
}

// Observe records a heartbeat that arrived from its sender now: LastSeen is
// now, and the peer is Skewed if hb says it is Resyncing, or if hb.Wall is
// more than skewLimit from now. hb's usage sample is added to the table's
// history.
// Each of hb.Peers is then an address hint, as for Hint. Observe takes the
// sender as the transport proved it, so the member view is not consulted for
// it here; it decides the sender's rank whenever the table is asked. The
// table keeps hb's slices; the caller must not change them afterwards.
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
	t.history.Add(hb.From, hb.Usage)
	now := t.clock.Now()
	e := t.peers[hb.From]
	if e == nil {
		e = &entry{}
		t.peers[hb.From] = e
	}
	wasConnected, before, pairs := e.connected(now), e.state(), t.skewedPairs(now)
	e.hb, e.lastSeen = hb, now
	e.skewed = hb.Resyncing || hb.Wall.Sub(now).Abs() > skewLimit
	e.seen, e.up = true, true
	if !e.behind(t.levelNow()) {
		e.inStep = sighting{at: now, mirrors: hb.Mirrors}
	}
	if calledAddr != "" && calledAddr == e.addr {
		e.answered = now
	}
	if !wasConnected || e.state() != before || !slices.Equal(t.skewedPairs(now), pairs) {
		t.changed.fire()
	}
	for _, p := range hints {
		t.hint(p, now)
	}
}

// Hint records that node p.ID may be reached at p.Addr, as discovery,
// peers.json, a join, a heartbeat's caller, or a peer's heartbeat says. A
// hint for this node itself, for a node that is not a member, or for a node
// the table has forgotten, is ignored, so gossip cannot bring back a removed
// node. A known node's address is replaced unless this node's own calls to
// it were answered within DownAfter: a working connection is never disturbed
// by gossip, and a node that moved gets the fresh hint even while it keeps
// calling in from its new address.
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
// than this node. It consults the member view without holding the table's
// lock.
func (t *Table) admissible(hints []PeerAddr) []PeerAddr {
	var kept []PeerAddr
	for _, p := range hints {
		if p.ID == t.self {
			continue
		}
		if _, ok := t.member(p.ID); ok {
			kept = append(kept, p)
		}
	}
	return kept
}

// hint applies an admissible address hint, unless the table has forgotten
// the node since admissible consulted the member view. t.mu must be held.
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

// withRank returns p with the Rank and Ranked that the member view gives it
// now. A recorded priority that rank.New refuses is a hard error, and
// withRank panics, naming the node: the member view must hold none. It
// consults the member view, so t.mu must not be held.
func (t *Table) withRank(p Peer) Peer {
	priority, ok := t.member(p.From)
	if !ok {
		return p
	}
	var err error
	if p.Rank, p.Ranked, err = rank.New(priority, p.Tier, p.From); err != nil {
		panic("membership: the member view records an invalid priority: " + err.Error())
	}
	return p
}

// Connected returns the peers heard from within DownAfter, inclusive, in
// order of UUID, each ranked by the member view as it is now.
func (t *Table) Connected() []Peer {
	out := t.connected()
	for i, p := range out {
		out[i] = t.withRank(p)
	}
	return out
}

// connected returns the peers heard from within DownAfter, in order of UUID,
// with no rank.
func (t *Table) connected() []Peer {
	return collect(t, func(_ uuid.UUID, e *entry) Peer { return e.peer(t.levelNow()) }, func(p Peer) uuid.UUID { return p.From })
}

// collect returns what view takes from the entry of each connected peer of t,
// in order of the UUID that id gives. view runs while t.mu is held.
func collect[T any](t *Table, view func(uuid.UUID, *entry) T, id func(T) uuid.UUID) []T {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock.Now()
	out := make([]T, 0, len(t.peers))
	for peer, e := range t.peers {
		if e.connected(now) {
			out = append(out, view(peer, e))
		}
	}
	slices.SortFunc(out, func(x, y T) int {
		a, b := id(x), id(y)
		return bytes.Compare(a[:], b[:])
	})
	return out
}

// Peer returns what the table knows about node id from its latest heartbeat,
// whether or not it is still connected, ranked by the member view as it is
// now. ok is false for a node that the table has no heartbeat from.
func (t *Table) Peer(id uuid.UUID) (p Peer, ok bool) {
	if p, ok = t.heard(id); !ok {
		return Peer{}, false
	}
	return t.withRank(p), true
}

// heard returns what the table knows about node id from its latest
// heartbeat, with no rank. ok is false for a node that the table has no
// heartbeat from.
func (t *Table) heard(id uuid.UUID) (Peer, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.peers[id]
	if e == nil || !e.seen {
		return Peer{}, false
	}
	return e.peer(t.levelNow()), true
}

// DeviceListings returns the devices that count of each of nodes, in order
// (the devices design, 7.6): this node's are own, and count as connected;
// a peer's are those its latest heartbeat reports, if it is connected, or
// was last heard from less than away ago, marked connected or not. A peer
// heard from longer ago, or never, lists none.
func (t *Table) DeviceListings(nodes []uuid.UUID, own []devices.Device, away time.Duration) []devices.Listing {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock.Now()
	var ls []devices.Listing
	for _, id := range nodes {
		if id == t.self {
			ls = append(ls, devices.Listing{Node: id, Connected: true, Devices: own})
			continue
		}
		e := t.peers[id]
		if e == nil || !e.seen {
			continue
		}
		if connected := e.connected(now); connected || now.Sub(e.lastSeen) < away {
			ls = append(ls, devices.Listing{Node: id, Connected: connected, Devices: slices.Clone(e.hb.Devices)})
		}
	}
	return ls
}

// Forget removes node id, its address and the usage samples its heartbeats
// carried from the table and its history, as when it is removed from the
// cluster, and the table never holds id again: a hint for it, or a heartbeat
// from it, that was under way at its removal is ignored. Forgetting this
// node itself, as when its own record leaves the member view, leaves its own
// samples, which the table never adds, in the history.
// No skewed pair names id any longer, though a peer reports it.
func (t *Table) Forget(id uuid.UUID) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock.Now()
	pairs := t.skewedPairs(now)
	t.forgotten[id] = true
	e := t.peers[id]
	delete(t.peers, id)
	if id != t.self { // this node's own samples are its daemon's, not the table's
		t.history.Forget(id)
	}
	if e != nil || !slices.Equal(t.skewedPairs(now), pairs) {
		t.changed.fire()
	}
	if e != nil && e.addr != "" {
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
	if e == nil || !e.seen || e.skewed {
		return
	}
	e.skewed = true
	t.changed.fire()
}

// SetClusterLevel tells the table the cluster's data level, 0 until it is
// told: a peer whose heartbeats report a lower one is Behind, and is neither
// a store peer nor chosen to lead. The level never goes down, so a lower one
// than the table was told before, as a store made anew holds, changes
// nothing.
func (t *Table) SetClusterLevel(level uint32) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if level <= t.level {
		return
	}
	t.level = level
	t.changed.fire()
}

// PresumeLevel has the table take the cluster for one at data level level,
// this node's build's, until the Runner has run for DownAfter: a peer below
// level is Behind meanwhile. The node may have been off as the level rose, and
// the first peer it hears may be a machine set back to an older release, which
// knows of no level: the node must not follow it, or take its records, before
// a member that knows the level has had that time to say it. It is no proof
// against a node that hears no such member by then: one it can't reach, or
// members that all missed the raise too. Nor does it help a node that ran, cut
// off from the network, as the level rose. In a cluster that is still being
// updated, whose level is lower, the node just waits as long to follow a
// leader on an older release.
func (t *Table) PresumeLevel(level uint32) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.presumed, t.presumedUntil = level, time.Time{}
	t.changed.fire()
}

// listen starts the time that the level PresumeLevel was given holds for, as
// the Runner starts.
func (t *Table) listen() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.presumedUntil = t.clock.Now().Add(DownAfter)
}

// levelNow returns the data level that a peer below is Behind: the
// cluster's, or the one the table presumes, if that is higher. t.mu must be
// held.
func (t *Table) levelNow() uint32 { return max(t.level, t.presumed) }

// clusterLevel returns the cluster's data level as the table was last told.
func (t *Table) clusterLevel() uint32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.level
}

// ErrLevelUnknown means that this node can't tell yet whether a peer's build is
// below the cluster's data level: it has no heartbeat from the peer, or has
// just started (PresumeLevel).
var ErrLevelUnknown = errors.New("not all members heard yet: try again in a moment")

// CheckLevel returns nil if node id's build is not below the cluster's data
// level, nor the one the table presumes, as its latest heartbeat says,
// connected or not. One below the cluster's is records.ErrOlderRelease, and
// one below the presumed alone ErrLevelUnknown. So is a node the table has no
// heartbeat from, unless both levels are 0, which no build is below.
func (t *Table) CheckLevel(id uuid.UUID) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch e := t.peers[id]; {
	case t.levelNow() == 0:
		return nil
	case e == nil || !e.seen:
		return ErrLevelUnknown
	case e.behind(t.level):
		return records.ErrOlderRelease
	case e.behind(t.levelNow()):
		return ErrLevelUnknown
	}
	return nil
}

// Release is what a node's heartbeats say of the release it runs.
type Release struct {
	Version   string // Report.Version
	DataLevel uint32 // Report.DataLevel
}

// Releases returns the release each connected peer reports.
func (t *Table) Releases() map[uuid.UUID]Release {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock.Now()
	releases := map[uuid.UUID]Release{}
	for id, e := range t.peers {
		if e.connected(now) {
			releases[id] = Release{Version: e.hb.Version, DataLevel: e.hb.DataLevel}
		}
	}
	return releases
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
// change is anything that alters which peers are connected, a connected peer's
// Tier, Eligible, Leader, Skewed or DataLevel, or the set of SkewedPairs; and
// Forget of a node the table holds, MarkSkewed, a new SetClusterLevel, and the
// start and the end of a presumed level (PresumeLevel). A
// heartbeat that changes only Wall, LastSeen, Peers, or its Report's other
// fields, as Usage, Checks or Mirrors, is no change, nor is one whose
// SkewedPeers leave the set of SkewedPairs as it was. Nor is a change of the
// member view, which the table only consults: the view's owner knows of it,
// and asks Leader and StorePeers again.
//
// A peer goes down by the passing of time, which nothing announces: the
// Runner sweeps the table every Interval, and a peer down by then fires
// OnChange, its skewed pairs gone with it. Connected and SkewedPairs are
// exact at any moment.
func (t *Table) OnChange() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.changed.wait()
}

// AddrsChanged returns a channel that is closed when KnownAddrs next changes.
func (t *Table) AddrsChanged() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.addrs.wait()
}

// sweep fires OnChange if a peer has gone down since OnChange last reported
// it connected, and ends a presumed level whose time is over, firing OnChange
// too.
func (t *Table) sweep() {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock.Now()
	changed := false
	if t.presumed != 0 && !t.presumedUntil.IsZero() && !now.Before(t.presumedUntil) {
		t.presumed = 0
		changed = true
	}
	for _, e := range t.peers {
		if e.up && !e.connected(now) {
			e.up = false
			changed = true
		}
	}
	if changed {
		t.changed.fire()
	}
}

// SkewedPair is two nodes whose clocks are too far apart for them to share
// records (spec section 12, "Clock skew"), A before B in order of UUID.
type SkewedPair struct{ A, B uuid.UUID }

// skewedPairOf returns the SkewedPair of nodes x and y.
func skewedPairOf(x, y uuid.UUID) SkewedPair {
	if bytes.Compare(y[:], x[:]) < 0 {
		x, y = y, x
	}
	return SkewedPair{A: x, B: y}
}

// compareSkewedPairs orders pairs by A, and then by B.
func compareSkewedPairs(p, q SkewedPair) int {
	if c := bytes.Compare(p.A[:], q.A[:]); c != 0 {
		return c
	}
	return bytes.Compare(p.B[:], q.B[:])
}

// SkewedPairs returns every skewed pair this node knows of (spec section 12,
// "Visibility"), each once, in order of A and then B: this node with each
// connected peer it counts Skewed, and each connected peer with each node
// its latest heartbeat reports skewed (Heartbeat.SkewedPeers). A peer's
// report goes when the peer goes down. A node the table has forgotten is in
// no pair. OnChange fires when the set changes.
func (t *Table) SkewedPairs() []SkewedPair {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.skewedPairs(t.clock.Now())
}

// skewedPairs is SkewedPairs at now. t.mu must be held.
func (t *Table) skewedPairs(now time.Time) []SkewedPair {
	known := map[SkewedPair]bool{}
	for id, e := range t.peers {
		if !e.connected(now) {
			continue
		}
		if e.skewed {
			known[skewedPairOf(t.self, id)] = true
		}
		for _, other := range e.hb.SkewedPeers {
			if !t.forgotten[other] {
				known[skewedPairOf(id, other)] = true
			}
		}
	}
	return slices.SortedFunc(maps.Keys(known), compareSkewedPairs)
}

// skewedPeers returns the connected peers this node counts skewed, in order
// of UUID, as its heartbeats report them (Heartbeat.SkewedPeers).
func (t *Table) skewedPeers() []uuid.UUID {
	var out []uuid.UUID
	for p := range t.choices() {
		if p.Skewed {
			out = append(out, p.From)
		}
	}
	return out
}

// StorePeers returns the peers this node keeps its store in step with, in
// order of UUID: the connected peers that the member view ranks now and that
// are neither skewed nor behind. These are the storePeers of
// Eligibility.Eligible.
func (t *Table) StorePeers() []uuid.UUID {
	var out []uuid.UUID
	for p := range t.choices() {
		if p.storePeer() {
			out = append(out, p.From)
		}
	}
	return out
}

// choice is what choosing among the connected peers reads of one.
type choice struct {
	id               uuid.UUID
	tier             int
	eligible, skewed bool
	behind           bool
}

// choices yields the connected peers, in order of UUID, each ranked by the
// member view as it is now, with only From, Tier, Eligible, Skewed and Behind
// set. Leader, StorePeers and skewedPeers run for every heartbeat this node
// sends or answers, so they copy none of what a peer reports.
func (t *Table) choices() iter.Seq[Peer] {
	seen := collect(t, func(id uuid.UUID, e *entry) choice {
		return choice{id: id, tier: e.hb.Tier, eligible: e.hb.Eligible, skewed: e.skewed, behind: e.behind(t.levelNow())}
	}, func(c choice) uuid.UUID { return c.id })
	return func(yield func(Peer) bool) {
		for _, c := range seen {
			p := Peer{Heartbeat: Heartbeat{From: c.id, Report: Report{Tier: c.tier, Eligible: c.eligible}}, Skewed: c.skewed, Behind: c.behind}
			if !yield(t.withRank(p)) {
				return
			}
		}
	}
}

// Leader returns the node that should lead: the lowest Rank among this node,
// if it is ranked and eligible, and the store peers that say they are
// eligible. ok is false when there is none. self is this node's Status, of
// which only Priority, Tier, and Eligible play a part: its rank is built from
// them as its peers' ranks are. A self that breaks a rule of Status is a
// programming error, and Leader panics.
func (t *Table) Leader(self Status) (id uuid.UUID, ok bool) {
	r, ranked, err := self.rank(t.self)
	if err != nil {
		panic("membership: Leader: this node's own status is invalid: " + err.Error())
	}
	var candidates []rank.Rank
	if ranked && self.Eligible {
		candidates = append(candidates, r)
	}
	for p := range t.choices() {
		if p.storePeer() && p.Eligible {
			candidates = append(candidates, p.Rank)
		}
	}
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
