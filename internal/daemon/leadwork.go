package daemon

import (
	"context"
	"sync"

	"github.com/szatmary/homestead/internal/membership"
)

// leadWork is what this node does by itself while it leads, begun by a call
// that doesn't wait for it, as a change of a container's image is
// (WhileLeading).
type leadWork struct {
	mu   sync.Mutex
	run  context.Context // of the node's run; nil while it runs no tasks
	term *leadTerm       // nil until work is begun
}

// leadTerm is the work of one time this node leads.
type leadTerm struct {
	ctx    context.Context
	cancel context.CancelFunc
	work   sync.WaitGroup
}

// end ends the work, if there is any, and returns once none runs.
func (l *leadWork) end() {
	l.mu.Lock()
	term := l.term
	l.term = nil
	l.mu.Unlock()
	if term != nil {
		term.cancel()
		term.work.Wait()
	}
}

// WhileLeading runs work by itself, with a context that ends as this node
// stops leading, or its run of its tasks ends, which waits for work to return.
// It returns once work has begun, or ErrNotLeader if this node doesn't lead,
// or runs no tasks.
func (c *Core) WhileLeading(work func(ctx context.Context)) error {
	if !c.IsLeader() {
		return ErrNotLeader
	}
	l := &c.leadWork
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.run == nil || l.run.Err() != nil {
		return ErrNotLeader
	}
	if l.term == nil {
		l.term = &leadTerm{}
		l.term.ctx, l.term.cancel = context.WithCancel(l.run)
	}
	term := l.term
	term.work.Go(func() { work(term.ctx) })
	return nil
}

// runLeadWork lets this node begin work while it leads (WhileLeading), until
// ctx ends.
func (c *Core) runLeadWork(ctx context.Context) error {
	l := &c.leadWork
	setRun := func(run context.Context) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.run = run
	}
	setRun(ctx)
	defer func() {
		setRun(nil)
		l.end()
	}()
	c.whenNotLeading(ctx, l.end)
	return nil
}

// whenNotLeading calls end every membership.Interval that this node doesn't
// lead, until ctx ends: end finds what was begun as the lead was lost too.
func (c *Core) whenNotLeading(ctx context.Context, end func()) {
	look := c.cfg.Clock.NewTicker(membership.Interval)
	defer look.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-look.C():
			if !c.IsLeader() {
				end()
			}
		}
	}
}
