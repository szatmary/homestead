package daemon

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/rank"
)

// node.json keeps a copy of this node's own priority (spec §6), so that the
// node knows its rank before it reaches anyone: NewCore chooses from it alone
// whether the node is a worker, which holds no store, or holds one
// (isWorker). Bootstrap and the join save it first; the node saves it again
// whenever its own record's priority changes (keepOwnPriority).

// isWorker reports whether a member is a worker, from p, its own priority as
// node.json in dir, its directory, records it: NEVER is a worker, which holds
// no store, and a ranked priority a member that holds one. It checks that dir
// holds a store just when p says it does. A priority that is not valid, as an
// unspecified one, is an error naming node.json; a store missing, or one held
// by a worker, is an error naming store.db.
func isWorker(dir string, p pb.Priority) (bool, error) {
	_, ranked, err := rank.PriorityValue(p)
	if err != nil {
		return false, fmt.Errorf("daemon: %s records no valid priority of this node (%w): its bootstrap or join did not finish; wipe the cluster state and set the node up again", nodefiles.LocalPath(dir), err)
	}
	held, err := storeIn(dir)
	switch {
	case err != nil:
		return false, err
	case ranked && !held:
		return false, fmt.Errorf("daemon: %s is missing: this node's priority, in %s, is %v, so it holds a store", nodefiles.StorePath(dir), nodefiles.LocalPath(dir), p)
	case !ranked && held:
		return false, fmt.Errorf("daemon: %s exists, but this node's priority, in %s, is NEVER: it is a worker, which holds no store", nodefiles.StorePath(dir), nodefiles.LocalPath(dir))
	}
	return !ranked, nil
}

// storeIn reports whether dir, a member's directory, holds a store.
func storeIn(dir string) (bool, error) {
	switch _, err := os.Stat(nodefiles.StorePath(dir)); {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("daemon: check for this node's store: %w", err)
	}
}

// ownPriority is this node's own priority as node.json holds it. A save that
// fails is logged at Error, once until its error changes, and the save that
// works again at Info: meanwhile the node runs on, would start again with the
// priority last saved, and tries the save again at the next change of the
// member view.
type ownPriority struct {
	dir      string
	failures *failureLog[struct{}]

	mu    sync.Mutex
	saved pb.Priority
}

func newOwnPriority(dir string, saved pb.Priority, log *slog.Logger) *ownPriority {
	return &ownPriority{dir: dir, failures: newFailureLog[struct{}](log, slog.LevelError, ""), saved: saved}
}

// keep saves p in node.json unless node.json holds it already, and reports
// whether it did not.
func (o *ownPriority) keep(p pb.Priority) (changed bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if p == o.saved {
		return false
	}
	if err := nodefiles.SavePriority(o.dir, p); err != nil {
		o.failures.failed(struct{}{}, "saving this node's priority to node.json failed: it runs on, and would start again with the priority last saved", err)
		return true
	}
	o.failures.recovered(struct{}{}, "saving this node's priority to node.json works again")
	o.saved = p
	return true
}

// keepOwnPriority saves to node.json this node's own priority, as the member
// view's APPROVED record of it gives it, if it is not the priority saved
// there. It returns that priority, and whether it was not; a view with no
// APPROVED record of this node changes nothing.
func (c *Core) keepOwnPriority() (pb.Priority, bool) {
	p, approved := c.view.member(c.view.self)
	if !approved {
		return p, false
	}
	return p, c.priority.keep(p)
}
