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
// "needs sudo homestead fix on hub1"; and the Doctor's Share folders
// check, which the heartbeats carry beside the Doctor's own, fails while a
// writable share's folder needs the fix, or a folder needs Full Disk Access
// on a Mac (foldersCheck). The check is contained: the containers that use
// such a share wait on it already, and the node runs the rest.
// LocalService.ShareFolders checks the folders at once, for `homestead
// fix`, and its check is taken in as the latest. No lock is held while a
// folder is checked, and the call waits for its check folderCheckLimit at
// most: a folder on a network filesystem that hangs holds up only its own
// checks.

// folderCheckLimit is how long LocalService.ShareFolders waits for its
// check of the folders.
const folderCheckLimit = 10 * time.Second

// The ways LocalService.ShareFolders fails.
var (
	errNoShareList = errors.New("no list of shares yet")
	errFoldersSlow = fmt.Errorf("the check of the share folders took over %v", folderCheckLimit)
)

// shareFolders is the latest check of the folders of the shares on this
// node.
type shareFolders struct {
	c        *Core
	failures *failurelog.Log[string] // of the folders that can't be used, by share ID
	// access is how a share's folder is checked: storage.FolderAccess, but
	// in tests.
	access func(node, dir string, ownDirs []string, readOnly bool) error

	mu      sync.Mutex
	shares  []records.Share // on this node, in order of ID
	listed  bool            // shares is set
	started uint64          // counts the checks started
	taken   uint64          // the count of the check taken in as the latest
	checked []checkedFolder // the latest check of each share, in order of ID
}

// checkedFolder is the check of a share's folder: nil if the share can use
// it, and otherwise why not, in a few words for the page
// (storage.FolderAccess).
type checkedFolder struct {
	share records.Share
	err   error
}

func newShareFolders(c *Core) *shareFolders {
	return &shareFolders{c: c, failures: failurelog.New[string](c.cfg.Log, slog.LevelWarn, "share"), access: storage.FolderAccess}
}

// set keeps the shares among shares that are on this node, which the next
// check checks.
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

// run checks the folders once a heartbeat, until ctx ends.
func (s *shareFolders) run(ctx context.Context) error {
	tick := s.c.cfg.Clock.NewTicker(membership.Interval)
	defer tick.Stop()
	for {
		s.check()
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C():
		}
	}
}

// check checks the folder of each share on this node, takes the check in as
// the latest unless one started after it was taken in first, and returns
// it, with whether this node has its list of shares yet. A folder that
// can't be used is logged once, until it can.
func (s *shareFolders) check() ([]checkedFolder, bool) {
	s.mu.Lock()
	shares, listed := s.shares, s.listed
	s.started++
	n := s.started
	s.mu.Unlock()
	name, own := s.c.nodeLabel(s.c.id.ID), nodefiles.OwnDirs(s.c.cfg.DataDir)
	checked := make([]checkedFolder, len(shares))
	failing := map[string]error{}
	for i, sh := range shares {
		err := s.access(name, sh.GetPath(), own, sh.GetReadOnly())
		checked[i] = checkedFolder{share: sh, err: err}
		if err != nil {
			failing[sh.ID] = fmt.Errorf("%s: %w", sh.GetPath(), err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if n > s.taken {
		s.checked, s.taken = checked, n
		s.failures.Settle(failing, "a share's folder can't be used as the share needs: its containers wait", "a share's folder can be used again")
	}
	return checked, listed
}

// writable checks the folders at once (check), and returns those of the
// writable shares, each once, in order of path: LocalService.ShareFolders.
// It fails if this node has no list of shares yet (errNoShareList), or the
// check takes over folderCheckLimit (errFoldersSlow), which goes on and is
// taken in once it ends.
func (s *shareFolders) writable() ([]*pb.LocalShareFolder, error) {
	type result struct {
		checked []checkedFolder
		listed  bool
	}
	done := make(chan result, 1)
	go func() {
		checked, listed := s.check()
		done <- result{checked, listed}
	}()
	var r result
	select {
	case r = <-done:
	case <-s.c.cfg.Clock.After(folderCheckLimit):
		return nil, errFoldersSlow
	}
	if !r.listed {
		return nil, errNoShareList
	}
	checked := r.checked
	var out []*pb.LocalShareFolder
	for _, f := range checked {
		path := f.share.GetPath()
		if f.share.GetReadOnly() || slices.ContainsFunc(out, func(o *pb.LocalShareFolder) bool { return o.GetPath() == path }) {
			continue
		}
		out = append(out, &pb.LocalShareFolder{Path: path, Problem: storage.ProblemOf(f.err)})
	}
	slices.SortFunc(out, func(a, b *pb.LocalShareFolder) int { return cmp.Compare(a.GetPath(), b.GetPath()) })
	return out, nil
}

// problems returns the shares whose folders the latest check found can't
// be used, and why, in order of ID.
func (s *shareFolders) problems() []membership.ShareProblem {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []membership.ShareProblem
	for _, f := range s.checked {
		if f.err != nil {
			out = append(out, membership.ShareProblem{Share: f.share.ID, Problem: f.err.Error()})
		}
	}
	return out
}

// doctorCheck returns the Share folders check of the latest check
// (foldersCheck), and whether it is shown: on a node that keeps a share.
func (s *shareFolders) doctorCheck() (doctor.Check, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return foldersCheck(s.checked)
}

// foldersCheck returns the Share folders check of checked, the folders of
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
