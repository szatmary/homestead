// Package hlc implements the hybrid logical clock behind record version
// stamps: later writes always carry later stamps, even when node wall clocks
// disagree, and stamps from a node whose clock runs far ahead are refused.
package hlc

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/szatmary/homestead/internal/clock"
)

// MaxDrift is how far ahead of the local wall clock an incoming stamp may be.
const MaxDrift = 10 * time.Minute

// ErrFuture is returned for a stamp beyond the local wall clock plus MaxDrift.
var ErrFuture = errors.New("hlc: stamp too far in the future")

// Stamp orders versions of a record: by Wall, then Counter, then Node.
type Stamp struct {
	Wall    int64 // Unix milliseconds
	Counter uint32
	Node    uuid.UUID
}

// Compare returns -1, 0, or 1 as a is earlier than, equal to, or later than b.
func (a Stamp) Compare(b Stamp) int {
	if c := cmp.Compare(a.Wall, b.Wall); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Counter, b.Counter); c != 0 {
		return c
	}
	return bytes.Compare(a.Node[:], b.Node[:])
}

// IsZero reports whether s is the zero stamp, which precedes every issued stamp.
func (s Stamp) IsZero() bool { return s == Stamp{} }

// Clock issues stamps for one node.
type Clock struct {
	node uuid.UUID
	wall clock.Clock

	mu     sync.Mutex
	latest Stamp
}

// New returns a Clock for node. latest is the newest stamp restored from disk
// (the zero Stamp for a new node); later stamps are issued after it.
func New(node uuid.UUID, wall clock.Clock, latest Stamp) *Clock {
	return &Clock{node: node, wall: wall, latest: latest}
}

// Now issues a stamp strictly later than every stamp issued or observed.
func (c *Clock) Now() Stamp {
	c.mu.Lock()
	defer c.mu.Unlock()
	if wall := c.wall.Now().UnixMilli(); wall > c.latest.Wall {
		c.latest = Stamp{Wall: wall, Node: c.node}
		return c.latest
	}
	c.latest = c.next(c.latest)
	return c.latest
}

// After issues the stamp that comes right after s, a stamp issued or observed,
// however long ago: any stamp that Now has issued since at a later wall time,
// on any node, is later. It is for a write that is to give way to another
// change of the record stamped s. It may not give way to one made in the same
// millisecond as s, or on a node whose wall clock hadn't reached s's yet: the
// counter, and then the node ID, decide between those two. Stamps that Now
// issues from here are later than it.
func (c *Clock) After(s Stamp) Stamp {
	c.mu.Lock()
	defer c.mu.Unlock()
	after := c.next(s)
	if after.Compare(c.latest) > 0 {
		c.latest = after
	}
	return after
}

// next returns this node's stamp of the counter after s's.
func (c *Clock) next(s Stamp) Stamp {
	if s.Counter == math.MaxUint32 {
		panic(fmt.Sprintf("hlc: counter exhausted at wall %d", s.Wall))
	}
	return Stamp{Wall: s.Wall, Counter: s.Counter + 1, Node: c.node}
}

// Observe records a stamp received from another node so later stamps follow
// it. It returns ErrFuture, changing nothing, if s is more than MaxDrift
// ahead of the wall clock.
func (c *Clock) Observe(s Stamp) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Future(s) {
		return fmt.Errorf("%w: wall %d is beyond local time plus %v", ErrFuture, s.Wall, MaxDrift)
	}
	if s.Compare(c.latest) > 0 {
		c.latest = s
	}
	return nil
}

// Latest returns the newest stamp issued or observed.
func (c *Clock) Latest() Stamp {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.latest
}

// AheadOfWall reports whether the latest stamp is more than MaxDrift ahead of
// the wall clock: this node holds data its own peers would refuse.
func (c *Clock) AheadOfWall() bool {
	return c.Future(c.Latest())
}

// Future reports whether s is more than MaxDrift ahead of the wall clock: a
// stamp Observe refuses.
func (c *Clock) Future(s Stamp) bool {
	return s.Wall > c.wall.Now().Add(MaxDrift).UnixMilli()
}
