// Package clock is the time seam: code that needs the time or a timer takes a
// Clock so tests can drive it with Fake instead of sleeping.
package clock

import "time"

// Clock supplies the wall-clock time, the time elapsed, and timers.
type Clock interface {
	Now() time.Time
	// Elapsed is the time elapsed since a moment of the clock's own, which
	// a jump of the wall time doesn't move: the difference of two readings
	// is the time between them, never negative.
	Elapsed() time.Duration
	NewTicker(d time.Duration) Ticker
	After(d time.Duration) <-chan time.Time
}

// Ticker delivers ticks on C until stopped.
type Ticker interface {
	C() <-chan time.Time
	Stop()
}

// Real returns the Clock backed by the system clock.
func Real() Clock { return realClock{} }

type realClock struct{}

// origin is the moment the real clock's Elapsed counts from, with Go's
// monotonic reading, which time.Since uses.
var origin = time.Now()

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) Elapsed() time.Duration                 { return time.Since(origin) }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }
func (realClock) NewTicker(d time.Duration) Ticker       { return realTicker{time.NewTicker(d)} }

type realTicker struct{ t *time.Ticker }

func (r realTicker) C() <-chan time.Time { return r.t.C }
func (r realTicker) Stop()               { r.t.Stop() }
