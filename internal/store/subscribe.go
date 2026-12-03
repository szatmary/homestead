package store

import "sync"

// subscribers fans written records out to subscriptions.
type subscribers struct {
	mu     sync.Mutex
	subs   map[*subscription]struct{}
	closed bool // the store is closed; no subscription is added again
}

// subscription queues records without bound so a slow reader never blocks a
// write; a goroutine drains the queue into out.
type subscription struct {
	out chan Record

	mu     sync.Mutex
	wake   *sync.Cond
	queue  []Record
	closed bool
	done   chan struct{}
}

// Subscribe returns a channel of every record written or applied after the
// call. cancel stops delivery and closes the channel; it is safe to call more
// than once. On a closed store the channel is already closed and cancel does
// nothing.
//
// Records from one writer arrive in that writer's commit order, but records
// from concurrent writers may arrive in a different order from the order they
// committed in. A subscriber must therefore merge what it receives with Wins
// rather than assume the latest arrival is the latest version.
func (s *Store) Subscribe() (ch <-chan Record, cancel func()) {
	sub := &subscription{out: make(chan Record), done: make(chan struct{})}
	sub.wake = sync.NewCond(&sub.mu)

	if !s.subs.add(sub) {
		close(sub.out)
		return sub.out, func() {}
	}
	go sub.pump()
	return sub.out, func() { s.subs.remove(sub) }
}

// add registers sub, reporting false if the store is already closed.
func (b *subscribers) add(sub *subscription) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	if b.subs == nil {
		b.subs = make(map[*subscription]struct{})
	}
	b.subs[sub] = struct{}{}
	return true
}

func (b *subscribers) publish(r Record) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for sub := range b.subs {
		sub.enqueue(r)
	}
}

func (b *subscribers) remove(sub *subscription) {
	b.mu.Lock()
	delete(b.subs, sub)
	b.mu.Unlock()
	sub.close()
}

func (b *subscribers) cancelAll() {
	b.mu.Lock()
	subs := b.subs
	b.subs = nil
	b.closed = true
	b.mu.Unlock()
	for sub := range subs {
		sub.close()
	}
}

func (sub *subscription) enqueue(r Record) {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	if sub.closed {
		return
	}
	sub.queue = append(sub.queue, r)
	sub.wake.Signal()
}

func (sub *subscription) close() {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	if sub.closed {
		return
	}
	sub.closed = true
	sub.queue = nil
	close(sub.done)
	sub.wake.Signal()
}

func (sub *subscription) pump() {
	defer close(sub.out)
	for {
		sub.mu.Lock()
		for len(sub.queue) == 0 && !sub.closed {
			sub.wake.Wait()
		}
		if sub.closed {
			sub.mu.Unlock()
			return
		}
		r := sub.queue[0]
		sub.queue = sub.queue[1:]
		sub.mu.Unlock()

		select {
		case sub.out <- r:
		case <-sub.done:
			return
		}
	}
}
