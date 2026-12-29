package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/storage"
)

// The folders of the shares this node keeps: the node checks each once a
// heartbeat, as its share needs it (storage.FolderAccess), with no Doctor
// run to wait for, so that a folder `sudo homestead fix` opened up shows so
// within a heartbeat. A share whose folder Homestead can't use goes into
// this node's heartbeats, among the shares it can't use, saying why, as
// "needs sudo homestead fix on hub1"; and the Doctor's Network folders
// check, which the heartbeats carry beside the Doctor's own, fails while a
// writable share's folder needs the fix, or a folder needs Full Disk Access
// on a Mac (foldersCheck). The check is contained: the containers that use
// such a share wait on it already, and the node runs the rest.
// LocalService.ShareFolders checks the folders of the writable shares at
// once, for `homestead fix`.
//
// Each folder is checked on its own (folderCheck), one check at a time,
// with no lock held while it runs: a folder on a network filesystem that
// hangs holds up only its own checks, and one goroutine until it answers,
// as a call stuck in the kernel can't be stopped. While a check runs over
// folderCheckLimit, the folder's verdict is errHangs: its share's problem,
// and the failure of LocalService.ShareFolders, which waits that long at
// most.

// folderCheckLimit is how long a folder's check runs before the folder is
// taken to hang.
const folderCheckLimit = 10 * time.Second

var (
	// errNoShareList is the failure of LocalService.ShareFolders on a node
	// with no list of shares yet.
	errNoShareList = errors.New("no list of shares yet")
	// errHangs is the verdict on a folder whose check runs over
	// folderCheckLimit, as one on a network filesystem whose server is
	// away, in a few words for the page.
	errHangs = errors.New("the folder doesn't answer")
)

// shareFolders is the checks of the folders of the shares on this node.
type shareFolders struct {
	c        *Core
	failures *failurelog.Log[string] // of the folders that can't be used, by share ID
	// access is how a share's folder is checked: storage.FolderAccess, but
	// in tests.
	access func(node, dir string, ownDirs []string, readOnly bool) error

	mu      sync.Mutex
	shares  []records.Share            // on this node, in order of ID
	listed  bool                       // shares is set
	folders map[folderKey]*folderCheck // of the shares' folders, and of one no share has now while its check runs
}

// folderKey is a share's folder as it is checked: by its path, for a
// share that is read only or not.
type folderKey struct {
	path     string
	readOnly bool
}

func keyOf(sh records.Share) folderKey { return folderKey{sh.GetPath(), sh.GetReadOnly()} }

// folderCheck is the checks of one folder, which run one at a time: each
// ask is answered by a check that starts after it (answer).
type folderCheck struct {
	asked    uint64        // counts the asks
	answered uint64        // the asks the latest verdict answers: all up to it
	err      error         // the latest verdict: nil if the share can use the folder, and otherwise why not (storage.FolderAccess)
	running  bool          // a check runs
	started  time.Time     // when the check running started
	ended    chan struct{} // closed as a check ends, and made anew
}

// verdict returns the folder's verdict at now, and whether it has one:
// errHangs while a check has run over folderCheckLimit, and otherwise the
// latest check's.
func (f *folderCheck) verdict(now time.Time) (checked bool, err error) {
	if f.running && now.Sub(f.started) > folderCheckLimit {
		return true, errHangs
	}
	return f.answered > 0, f.err
}

// checkedFolder is the verdict on a share's folder: nil if the share can
// use it, and otherwise why not, in a few words for the page.
type checkedFolder struct {
	share records.Share
	err   error
}

func newShareFolders(c *Core) *shareFolders {
	return &shareFolders{
		c:        c,
		failures: failurelog.New[string](c.cfg.Log, slog.LevelWarn, "share"),
		access:   storage.FolderAccess,
		folders:  map[folderKey]*folderCheck{},
	}
}

// set keeps the shares among shares that are on this node, whose folders
// the next checks check.
func (s *shareFolders) set(shares []records.Share) {
	var mine []records.Share
	for _, sh := range shares {
		if sh.Node() == s.c.id.ID {
			mine = append(mine, sh)
		}
	}
	slices.SortFunc(mine, func(a, b records.Share) int { return cmp.Compare(a.ID, b.ID) })
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shares, s.listed = mine, true
}

// list returns the shares on this node, and whether it has its list of
// them yet.
func (s *shareFolders) list() ([]records.Share, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.shares), s.listed
}

// run checks the folders once a heartbeat (checkAll), until ctx ends.
func (s *shareFolders) run(ctx context.Context) error {
	tick := s.c.cfg.Clock.NewTicker(membership.Interval)
	defer tick.Stop()
	for {
		s.checkAll()
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C():
		}
	}
}

// checkAll starts a check of each share's folder on this node that has
// none running, logs the folders that can't be used by the verdicts so
// far, and lets go of the checks of folders no share has, but one that
// runs.
func (s *shareFolders) checkAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	used := map[folderKey]bool{}
	for _, sh := range s.shares {
		key := keyOf(sh)
		used[key] = true
		if f := s.folders[key]; f == nil || !f.running {
			s.askLocked(key)
		}
	}
	for key, f := range s.folders {
		if !used[key] && !f.running {
			delete(s.folders, key)
		}
	}
	s.settleLocked()
}

// askLocked asks a check of the folder key, which starts at once unless
// one runs, and returns the folder's checks and the ask's number, which
// the verdict answers once answered reaches it.
func (s *shareFolders) askLocked(key folderKey) (*folderCheck, uint64) {
	f := s.folders[key]
	if f == nil {
		f = &folderCheck{ended: make(chan struct{})}
		s.folders[key] = f
	}
	f.asked++
	if !f.running {
		f.running, f.started = true, s.c.cfg.Clock.Now()
		go s.answer(key, f, f.asked)
	}
	return f, f.asked
}

// answer checks the folder key, whose checks are f, for the asks up to n,
// and again, for the asks made meanwhile, until none waits, taking in each
// verdict as the latest.
func (s *shareFolders) answer(key folderKey, f *folderCheck, n uint64) {
	for {
		err := s.access(s.c.nodeLabel(s.c.id.ID), key.path, nodefiles.OwnDirs(s.c.cfg.DataDir), key.readOnly)
		s.mu.Lock()
		f.err, f.answered = err, n
		close(f.ended)
		f.ended = make(chan struct{})
		if f.asked == n {
			f.running = false
		} else {
			n, f.started = f.asked, s.c.cfg.Clock.Now()
		}
		running := f.running
		s.settleLocked()
		s.mu.Unlock()
		if !running {
			return
		}
	}
}

// checkedLocked returns the verdict on the folder of each share on this
// node that has one, in order of ID.
func (s *shareFolders) checkedLocked() []checkedFolder {
	now := s.c.cfg.Clock.Now()
	var out []checkedFolder
	for _, sh := range s.shares {
		f := s.folders[keyOf(sh)]
		if f == nil {
			continue
		}
		if checked, err := f.verdict(now); checked {
			out = append(out, checkedFolder{share: sh, err: err})
		}
	}
	return out
}

// settleLocked logs each folder that can't be used, by the verdicts so
// far, once, until it can.
func (s *shareFolders) settleLocked() {
	failing := map[string]error{}
	for _, f := range s.checkedLocked() {
		if f.err != nil {
			failing[f.share.ID] = fmt.Errorf("%s: %w", f.share.GetPath(), f.err)
		}
	}
	s.failures.Settle(failing, "a network folder can't be used as its containers need: its containers wait", "a network folder can be used again")
}

// writable checks the folders of the writable shares on this node at
// once, and returns them, each once, in order of path, by the verdict of a
// check started at the call: LocalService.ShareFolders. It fails if this
// node has no list of shares yet (errNoShareList), or a folder's verdict
// doesn't come within folderCheckLimit (errHangs, naming it).
func (s *shareFolders) writable() ([]*pb.LocalShareFolder, error) {
	type asked struct {
		key folderKey
		f   *folderCheck
		n   uint64
	}
	s.mu.Lock()
	if !s.listed {
		s.mu.Unlock()
		return nil, errNoShareList
	}
	var all []asked
	for _, sh := range s.shares {
		key := keyOf(sh)
		if key.readOnly || slices.ContainsFunc(all, func(a asked) bool { return a.key == key }) {
			continue
		}
		f, n := s.askLocked(key)
		all = append(all, asked{key, f, n})
	}
	s.mu.Unlock()
	limit := s.c.cfg.Clock.After(folderCheckLimit)
	out := make([]*pb.LocalShareFolder, 0, len(all))
	for _, a := range all {
		err, ok := s.await(a.f, a.n, limit)
		if !ok {
			return nil, fmt.Errorf("%s: %w", a.key.path, errHangs)
		}
		out = append(out, &pb.LocalShareFolder{Path: a.key.path, Problem: storage.ProblemOf(err)})
	}
	slices.SortFunc(out, func(a, b *pb.LocalShareFolder) int { return cmp.Compare(a.GetPath(), b.GetPath()) })
	return out, nil
}

// await returns the verdict of f that answers ask n, once there is one;
// ok is false if limit fires first.
func (s *shareFolders) await(f *folderCheck, n uint64, limit <-chan time.Time) (verdict error, ok bool) {
	for {
		s.mu.Lock()
		answered, err, ended := f.answered, f.err, f.ended
		s.mu.Unlock()
		if answered >= n {
			return err, true
		}
		select {
		case <-ended:
		case <-limit:
			return nil, false
		}
	}
}

// problems returns the shares whose folders can't be used, by the
// verdicts so far, and why, in order of ID.
func (s *shareFolders) problems() []membership.ShareProblem {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []membership.ShareProblem
	for _, f := range s.checkedLocked() {
		if f.err != nil {
			out = append(out, membership.ShareProblem{Share: f.share.ID, Problem: f.err.Error()})
		}
	}
	return out
}

// doctorCheck returns the Network folders check of the verdicts so far
// (foldersCheck), and whether it is shown: on a node that keeps a share.
func (s *shareFolders) doctorCheck() (doctor.Check, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return foldersCheck(s.checkedLocked())
}

// foldersCheck returns the Network folders check of checked, the folders of
// the shares on a node, and whether it is shown: when there is one. It
// fails while a writable share's folder needs `sudo homestead fix`, and
// otherwise while a folder needs Full Disk Access, which the fix can't
// give; a folder with any other problem is the page's to show, on its
// share.
func foldersCheck(checked []checkedFolder) (doctor.Check, bool) {
	if len(checked) == 0 {
		return doctor.Check{}, false
	}
	var all, cantWrite, kept []string
	for _, f := range checked {
		all = append(all, f.share.GetPath())
		switch storage.ProblemOf(f.err) {
		case pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_WRITE:
			cantWrite = append(cantWrite, f.share.GetPath())
		case pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_FULL_DISK_ACCESS:
			kept = append(kept, f.share.GetPath())
		}
	}
	check := doctor.Check{Name: doctor.ShareFoldersCheck, OK: true, Found: folderCount(len(distinct(all))), Contained: true}
	switch {
	case len(cantWrite) > 0:
		check.OK, check.Found, check.Fix = false, "Homestead can't write "+foldersNamed(cantWrite), doctor.FixCommand
	case len(kept) > 0:
		check.OK, check.Found, check.Fix = false, "macOS keeps Homestead from "+foldersNamed(kept), doctor.FullDiskAccess
	}
	return check, true
}

// foldersNamed is paths in a few words: the one path, or how many.
func foldersNamed(paths []string) string {
	if paths = distinct(paths); len(paths) == 1 {
		return paths[0]
	}
	return folderCount(len(paths))
}

// distinct returns paths sorted, each once.
func distinct(paths []string) []string {
	paths = slices.Clone(paths)
	slices.Sort(paths)
	return slices.Compact(paths)
}

// folderCount is n folders, in words.
func folderCount(n int) string {
	if n == 1 {
		return "1 folder"
	}
	return fmt.Sprintf("%d folders", n)
}

// mergedShareProblems returns the problems of folders, the shares whose
// folders on this node can't be used, and of using, the shares this node's
// containers can't use, each share once, in order of ID: a share's folder
// problem is why it can't be used here too.
func mergedShareProblems(folders, using []membership.ShareProblem) []membership.ShareProblem {
	out := slices.Clone(folders)
	for _, p := range using {
		if !slices.ContainsFunc(out, func(o membership.ShareProblem) bool { return o.Share == p.Share }) {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b membership.ShareProblem) int { return cmp.Compare(a.Share, b.Share) })
	return out
}
