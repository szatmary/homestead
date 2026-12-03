// Package hlc implements the hybrid logical clock behind record version
// stamps: later writes always carry later stamps, even when node wall clocks
// disagree, and stamps from a node whose clock runs far ahead are refused.
package hlc

import (
	"bytes"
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
	switch {
	case a.Wall != b.Wall:
		return compareInt(a.Wall > b.Wall)
	case a.Counter != b.Counter:
		return compareInt(a.Counter > b.Counter)
	}
	return bytes.Compare(a.Node[:], b.Node[:])
}

func compareInt(greater bool) int {
	if greater {
		return 1
	}
	return -1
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
	if c.latest.Counter == math.MaxUint32 {
		panic(fmt.Sprintf("hlc: counter exhausted at wall %d", c.latest.Wall))
	}
	c.latest = Stamp{Wall: c.latest.Wall, Counter: c.latest.Counter + 1, Node: c.node}
	return c.latest
}

// Observe records a stamp received from another node so later stamps follow
// it. It returns ErrFuture, changing nothing, if s is more than MaxDrift
// ahead of the wall clock.
func (c *Clock) Observe(s Stamp) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s.Wall > c.wallLimit() {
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
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.latest.Wall > c.wallLimit()
}

// wallLimit is the newest Wall, in Unix milliseconds, that is not too far ahead.
func (c *Clock) wallLimit() int64 {
	return c.wall.Now().Add(MaxDrift).UnixMilli()
}
