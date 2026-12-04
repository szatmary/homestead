package auth

import (
	"sync"
	"time"

	"github.com/szatmary/homestead/internal/clock"
)

// The limits on attempts to log in or complete setup (spec §15, "Setup and
// login").
const (
	// firstDelay is how long an address waits after its first failure. Each
	// further failure doubles the wait, up to maxDelay.
	firstDelay = time.Second
	maxDelay   = 5 * time.Minute
	// forgetAfter is how long after its last failure an address's failures
	// are forgotten: it starts again from none, and the limiter no longer
	// holds it. It is far longer than maxDelay, so an address that keeps
	// failing stays at maxDelay.
	forgetAfter = time.Hour
	// maxAttemptsPerSecond is the most attempts the limiter allows in any
	// second, from all addresses together.
	maxAttemptsPerSecond = 5
)

// Limiter slows down attempts to log in or complete setup, as the node that
// checks the password or code counts them, in memory. Each address waits
// after a failure, 1 second after its first and twice as long after each
// further one, up to 5 minutes, until it succeeds or an hour passes with no
// failure. And at most 5 attempts a second are allowed overall. It is safe
// for concurrent use.
type Limiter struct {
	clock clock.Clock

	mu    sync.Mutex
	addrs map[string]failures
	// recent holds the times of the last maxAttemptsPerSecond attempts
	// allowed, oldest at next.
	recent [maxAttemptsPerSecond]time.Time
	next   int
}

// failures are an address's failures since its last success.
type failures struct {
	count int
	last  time.Time // the time of the last
	until time.Time // when its wait ends
}

// NewLimiter returns a Limiter that has seen no attempt, which reads the time
// from c.
func NewLimiter(c clock.Clock) *Limiter {
	return &Limiter{clock: c, addrs: map[string]failures{}}
}

// Allow reports whether an attempt from addr may be made now, and counts it
// if so. It is false while addr waits after a failure, which counts nothing,
// and while maxAttemptsPerSecond attempts were allowed in the last second.
func (l *Limiter) Allow(addr string) bool {
	now := l.clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Before(l.addrs[addr].until) {
		return false
	}
	if now.Sub(l.recent[l.next]) < time.Second {
		return false
	}
	l.recent[l.next] = now
	l.next = (l.next + 1) % len(l.recent)
	return true
}

// Fail records a failed attempt from addr, which must wait before its next.
// It forgets every address whose last failure is forgetAfter or more ago.
func (l *Limiter) Fail(addr string) {
	now := l.clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for a, f := range l.addrs {
		if now.Sub(f.last) >= forgetAfter {
			delete(l.addrs, a)
		}
	}
	f := l.addrs[addr]
	f.count++
	f.last = now
	f.until = now.Add(backoff(f.count))
	l.addrs[addr] = f
}

// Succeed records a successful attempt from addr, which forgets its
// failures.
func (l *Limiter) Succeed(addr string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.addrs, addr)
}

// backoff is how long an address waits after its count-th failure in a row:
// firstDelay, doubled for each failure after the first, up to maxDelay.
func backoff(count int) time.Duration {
	d := firstDelay
	for i := 1; i < count && d < maxDelay; i++ {
		d *= 2
	}
	return min(d, maxDelay)
}
