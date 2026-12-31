package daemon

import "sync"

// roleLock is the lock of a node's role (Core.roleMu): held for reading by
// any number of callers that use the store, and for writing by the release of
// the store. As with a sync.RWMutex, one that waits to write holds off those
// that come to read after it, so a holder must not lock it again.
//
// It isn't a sync.RWMutex because a leave holds it for as long as its hand-off
// takes, up to HandoffTimeout, each try a tick of the clock after the last
// (Core.Leave), and the end of the node's run waits for it meanwhile. In the
// tests' synctest bubbles, the clock moves only while every goroutine is
// durably blocked. A wait for a sync.Cond is that, and one for a mutex is not:
// the clock would stand still, and the leave never end.
type roleLock struct {
	mu      sync.Mutex // held only to look at and change the fields below
	changed *sync.Cond // on mu: readers or writing changed
	readers int
	writing bool // whether a writer holds the lock, or waits for its readers
}

func newRoleLock() *roleLock {
	l := &roleLock{}
	l.changed = sync.NewCond(&l.mu)
	return l
}

// RLock takes the lock for reading, once no writer holds it or waits for it.
func (l *roleLock) RLock() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for l.writing {
		l.changed.Wait()
	}
	l.readers++
}

// RUnlock ends one RLock.
func (l *roleLock) RUnlock() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.readers == 0 {
		panic("daemon: RUnlock of a role lock that nobody holds for reading")
	}
	l.readers--
	l.changed.Broadcast()
}

// Lock takes the lock for writing, once nobody else holds it.
func (l *roleLock) Lock() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for l.writing {
		l.changed.Wait()
	}
	l.writing = true
	for l.readers > 0 {
		l.changed.Wait()
	}
}

// Unlock ends Lock.
func (l *roleLock) Unlock() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.writing {
		panic("daemon: Unlock of a role lock that nobody holds for writing")
	}
	l.writing = false
	l.changed.Broadcast()
}
