package daemon

import (
	"log/slog"
	"sync"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// localFile is what node.json holds that changes while the node runs: this
// node's own priority (priority.go), and the cluster's data level
// (datalevel.go). It makes one change at a time. A save that fails is logged
// at Error, once until its error changes, and the save that works again at
// Info: meanwhile the node runs on, would start again with what was last
// saved, and tries the save again as the member view, or the level, is next
// loaded.
type localFile struct {
	dir        string
	priorities *failurelog.Log[struct{}] // of the saves of the priority
	levels     *failurelog.Log[struct{}] // of the saves of the level

	mu    sync.Mutex
	saved nodefiles.Local
}

// newLocalFile returns the localFile of the node in dir, whose node.json
// holds saved.
func newLocalFile(dir string, saved nodefiles.Local, log *slog.Logger) *localFile {
	return &localFile{
		dir:        dir,
		priorities: failurelog.New[struct{}](log, slog.LevelError, ""),
		levels:     failurelog.New[struct{}](log, slog.LevelError, ""),
		saved:      saved,
	}
}

// keepPriority saves p in node.json unless node.json holds it already.
func (f *localFile) keepPriority(p pb.Priority) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p == f.saved.Priority {
		return
	}
	if err := nodefiles.SavePriority(f.dir, p); err != nil {
		f.priorities.Failed(struct{}{}, "saving this node's priority to node.json failed: it runs on, and would start again with the priority last saved", err)
		return
	}
	f.priorities.Recovered(struct{}{}, "saving this node's priority to node.json works again")
	f.saved.Priority = p
}

// savePriority saves p in node.json, as a step of a role change, which fails
// with its error. It is no failure of keepPriority's, which goes on as it
// was.
func (f *localFile) savePriority(p pb.Priority) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := nodefiles.SavePriority(f.dir, p); err != nil {
		return err
	}
	f.saved.Priority = p
	return nil
}

// keepLevel saves level, the cluster's data level, in node.json, unless
// node.json holds it already, or a higher one: the level never goes down.
func (f *localFile) keepLevel(level uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if level <= f.saved.DataLevel {
		return
	}
	if err := nodefiles.SaveDataLevel(f.dir, level); err != nil {
		f.levels.Failed(struct{}{}, "saving the cluster's data level to node.json failed: this node runs on, and would start again with the level last saved", err)
		return
	}
	f.levels.Recovered(struct{}{}, "saving the cluster's data level to node.json works again")
	f.saved.DataLevel = level
}
