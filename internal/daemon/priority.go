package daemon

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/rank"
)

// node.json keeps a copy of this node's own priority (spec §6), so that the
// node knows its rank before it reaches anyone: NewCore chooses from it alone
// whether the node is a worker, which holds no store, or holds one
// (isWorker). Bootstrap and the join save it first; the node saves it again
// whenever its own record's priority changes to another rank
// (keepOwnPriority), and as a step of a change across NEVER, a role change
// (role.go), which orders its steps so that a crash at any point leaves
// files that isWorker accepts:
//   - a promotion creates store.db, saves its rank, then deletes
//     members.json;
//   - a demotion saves members.json, saves NEVER, then deletes store.db.

// isWorker reports whether a member is a worker, from p, its own priority as
// node.json in dir, its directory, records it: NEVER is a worker, which holds
// no store, and a ranked priority a member that holds one. A priority that is
// not valid, as an unspecified one, is an error naming node.json, and a
// ranked member's store missing an error naming store.db: no role change
// leaves either. The files of the other role, left by a role change that a
// crash cut short, are removed, and each logged at Warn: members.json of a
// member that holds a store; or store.db of a worker, and the copy of it
// that a compaction a crash cut short leaves (nodefiles.StoreCompactPath),
// which holds the node's wrap of the data key, as store.db does.
func isWorker(dir string, p pb.Priority, log *slog.Logger) (bool, error) {
	_, ranked, err := rank.PriorityValue(p)
	if err != nil {
		return false, fmt.Errorf("daemon: %s records no valid priority of this node (%w): its bootstrap or join did not finish; %s", nodefiles.LocalPath(dir), err, nodefiles.StartAfresh(dir))
	}
	held, err := storeIn(dir)
	switch {
	case err != nil:
		return false, err
	case ranked && !held:
		return false, fmt.Errorf("daemon: %s is missing: this node's priority, in %s, is %v, so it holds a store", nodefiles.StorePath(dir), nodefiles.LocalPath(dir), p)
	}
	leftovers := []string{nodefiles.MembersPath(dir)}
	if !ranked {
		leftovers = []string{nodefiles.StorePath(dir), nodefiles.StoreCompactPath(dir)}
	}
	for _, leftover := range leftovers {
		removed, err := removeIfThere(leftover)
		if err != nil {
			return false, fmt.Errorf("daemon: remove %s, left by a role change that did not finish: %w", leftover, err)
		}
		if removed {
			log.Warn("removed a file left by a change of this node's role that did not finish: this node's priority, in node.json, says it does not use it", "file", leftover, "priority", p)
		}
	}
	return !ranked, nil
}

// removeIfThere removes the file at path, and reports whether there was one.
func removeIfThere(path string) (bool, error) {
	switch err := os.Remove(path); {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, err
	}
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
	failures *failurelog.Log[struct{}]

	mu    sync.Mutex
	saved pb.Priority
}

func newOwnPriority(dir string, saved pb.Priority, log *slog.Logger) *ownPriority {
	return &ownPriority{dir: dir, failures: failurelog.New[struct{}](log, slog.LevelError, ""), saved: saved}
}

// keep saves p in node.json unless node.json holds it already.
func (o *ownPriority) keep(p pb.Priority) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if p == o.saved {
		return
	}
	if err := nodefiles.SavePriority(o.dir, p); err != nil {
		o.failures.Failed(struct{}{}, "saving this node's priority to node.json failed: it runs on, and would start again with the priority last saved", err)
		return
	}
	o.failures.Recovered(struct{}{}, "saving this node's priority to node.json works again")
	o.saved = p
}

// save saves p in node.json, as a step of a role change, which fails with
// its error. It is no failure of keep's: keep goes on as it was.
func (o *ownPriority) save(p pb.Priority) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := nodefiles.SavePriority(o.dir, p); err != nil {
		return err
	}
	o.saved = p
	return nil
}

// keepOwnPriority saves to node.json this node's own priority, as the member
// view's APPROVED record of it gives it, if that priority is ranked and is
// not the priority saved there. A change to or from NEVER is a role change,
// which saves the priority as one of its steps (role.go): a view that does
// not rank this node changes nothing.
func (c *Core) keepOwnPriority() {
	if p, ranked := c.view.own(); ranked {
		c.priority.keep(p)
	}
}
