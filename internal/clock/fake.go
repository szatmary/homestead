package clock

import (
	"sync"
	"time"
)

// tickerChannelCapacity bounds how many undelivered ticks a fake ticker holds.
// Overflowing it means a test advanced far past a reader that never drains.
const tickerChannelCapacity = 1024

// Fake is a Clock driven by hand. Its wall time can jump (Set) independently
// of elapsed time (Advance), as a real wall clock can; timers and tickers
// follow elapsed time only, like Go's monotonic timers.
type Fake struct {
	mu      sync.Mutex
	wall    time.Time
	elapsed time.Duration
	timers  map[*fakeTimer]struct{}
	created uint64 // timers created so far; numbers each new timer
}

type fakeTimer struct {
	fake   *Fake
	seq    uint64        // creation order, which breaks ties between timers due together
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

// Elapsed is the time Advance has moved the clock by, since NewFake.
func (f *Fake) Elapsed() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.elapsed
}

func (f *Fake) NewTicker(d time.Duration) Ticker {
	if d <= 0 {
		panic("clock: non-positive interval for NewTicker")
	}
	return f.addTimer(d, d, tickerChannelCapacity)
}

// After delivers the wall time once d has elapsed. Like time.After, a
// non-positive d delivers at once.
func (f *Fake) After(d time.Duration) <-chan time.Time {
	if d <= 0 {
		ch := make(chan time.Time, 1)
		ch <- f.Now()
		return ch
	}
	return f.addTimer(d, 0, 1).ch
}

func (f *Fake) addTimer(d, period time.Duration, capacity int) *fakeTimer {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := &fakeTimer{fake: f, seq: f.created, due: f.elapsed + d, period: period, ch: make(chan time.Time, capacity)}
	f.created++
	f.timers[t] = struct{}{}
	return t
}

// Advance moves both wall time and elapsed time forward by d, firing every
// timer and ticker that falls due, in order of due time and, for timers due
// together, in order of creation. A negative d panics: Set moves the wall
// time backwards, and elapsed time never goes back.
func (f *Fake) Advance(d time.Duration) {
	if d < 0 {
		panic("clock: negative duration for Advance; use Set to move the wall time backwards")
	}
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

// earliestDue returns the timer due soonest at or before target, the first
// created among those due together, or nil.
func (f *Fake) earliestDue(target time.Duration) *fakeTimer {
	var best *fakeTimer
	for t := range f.timers {
		if t.due > target {
			continue
		}
		if best == nil || t.due < best.due || (t.due == best.due && t.seq < best.seq) {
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
