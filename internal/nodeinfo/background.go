package nodeinfo

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/szatmary/homestead/internal/clock"
)

// missedReads is how many intervals old a background's result may be.
const missedReads = 3

// background reads a source that can block for good, as a failing drive or a
// stuck ZFS does, beside its caller, who never waits: latest gives the last
// result, and starts the next read when it is due. One read runs at a time,
// so a source that blocks holds one goroutine, which nothing waits for.
type background[T any] struct {
	clock clock.Clock
	every time.Duration // from the start of one read to that of the next
	read  func(context.Context) (T, error)

	mu      sync.Mutex
	started bool // whether any read has
	reading bool
	begun   time.Duration // when the latest read started, by clock.Elapsed
	// ended is when the last result came; until one has, when the first read
	// started.
	ended time.Duration
	value T // the last result: zero until there is one, and with err
	err   error
}

func newBackground[T any](c clock.Clock, every time.Duration, read func(context.Context) (T, error)) *background[T] {
	return &background[T]{clock: c, every: every, read: read}
}

// latest is the last read's result, or an error once that is more than
// missedReads intervals old. Until the first read ends, or has had that long
// to, it is the zero value without an error. A read that latest starts goes on
// after it returns, and ends early if ctx does.
func (b *background[T]) latest(ctx context.Context) (T, error) {
	now := b.clock.Elapsed()
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.started {
		b.started, b.ended = true, now
		b.start(ctx, now)
	} else if !b.reading && now-b.begun >= b.every {
		b.start(ctx, now)
	}
	if limit := missedReads * b.every; now-b.ended > limit {
		var none T
		return none, fmt.Errorf("no answer for over %v", limit)
	}
	return b.value, b.err
}

// start starts a read. b.mu must be held.
func (b *background[T]) start(ctx context.Context, now time.Duration) {
	b.reading, b.begun = true, now
	go func() {
		value, err := b.read(ctx)
		b.mu.Lock()
		defer b.mu.Unlock()
		b.reading, b.ended = false, b.clock.Elapsed()
		b.value, b.err = value, err
	}()
}
