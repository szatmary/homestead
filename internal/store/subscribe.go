package store

import "sync"

// subscribers fans written records out to subscriptions.
type subscribers struct {
	mu   sync.Mutex
	subs map[*subscription]struct{}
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
// call, in commit order per writer. cancel stops delivery and closes the
// channel; it is safe to call more than once.
func (s *Store) Subscribe() (ch <-chan Record, cancel func()) {
	sub := &subscription{out: make(chan Record), done: make(chan struct{})}
	sub.wake = sync.NewCond(&sub.mu)

	s.subs.mu.Lock()
	if s.subs.subs == nil {
		s.subs.subs = make(map[*subscription]struct{})
	}
	s.subs.subs[sub] = struct{}{}
	s.subs.mu.Unlock()

	go sub.pump()
	return sub.out, func() { s.subs.remove(sub) }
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
