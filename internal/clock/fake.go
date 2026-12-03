package clock

import (
	"sync"
	"time"
)

// fakeChannelCapacity bounds how many undelivered ticks a fake timer holds.
// Overflowing it means a test advanced far past a reader that never drains.
const fakeChannelCapacity = 1024

// Fake is a Clock driven by hand. Its wall time can jump (Set) independently
// of elapsed time (Advance), as a real wall clock can; timers and tickers
// follow elapsed time only, like Go's monotonic timers.
type Fake struct {
	mu      sync.Mutex
	wall    time.Time
	elapsed time.Duration
	timers  map[*fakeTimer]struct{}
}

type fakeTimer struct {
	fake   *Fake
	due    time.Duration // elapsed time at which it next fires
	period time.Duration // zero for a one-shot timer
	ch     chan time.Time
}

// NewFake returns a Fake whose wall time is start.
func NewFake(start time.Time) *Fake {
	return &Fake{wall: start, timers: make(map[*fakeTimer]struct{})}
}

func (f *Fake) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.wall
}

func (f *Fake) NewTicker(d time.Duration) Ticker {
	if d <= 0 {
		panic("clock: non-positive interval for NewTicker")
	}
	return f.addTimer(d, d)
}

func (f *Fake) After(d time.Duration) <-chan time.Time {
	return f.addTimer(d, 0).ch
}

func (f *Fake) addTimer(d, period time.Duration) *fakeTimer {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := &fakeTimer{fake: f, due: f.elapsed + d, period: period, ch: make(chan time.Time, fakeChannelCapacity)}
	f.timers[t] = struct{}{}
	return t
}

// Advance moves both wall time and elapsed time forward by d, firing every
// timer and ticker that falls due, in order.
func (f *Fake) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	target := f.elapsed + d
	for {
		next := f.earliestDue(target)
		if next == nil {
			break
		}
		f.step(next.due - f.elapsed)
		next.fire(f.wall)
		if next.period > 0 {
			next.due += next.period
		} else {
			delete(f.timers, next)
		}
	}
	f.step(target - f.elapsed)
}

// Set jumps the wall time, forwards or backwards. It fires nothing and does
// not change elapsed time.
func (f *Fake) Set(t time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.wall = t
}

func (f *Fake) step(d time.Duration) {
	f.elapsed += d
	f.wall = f.wall.Add(d)
}

// earliestDue returns the timer due soonest at or before target, or nil.
func (f *Fake) earliestDue(target time.Duration) *fakeTimer {
	var best *fakeTimer
	for t := range f.timers {
		if t.due <= target && (best == nil || t.due < best.due) {
			best = t
		}
	}
	return best
}

func (t *fakeTimer) fire(at time.Time) {
	select {
	case t.ch <- at:
	default:
		panic("clock: fake timer channel full; the test is not draining it")
	}
}

func (t *fakeTimer) C() <-chan time.Time { return t.ch }

func (t *fakeTimer) Stop() {
	t.fake.mu.Lock()
	defer t.fake.mu.Unlock()
	delete(t.fake.timers, t)
}
