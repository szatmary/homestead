package storage

import (
	"errors"
	"io/fs"
	"testing"

	"golang.org/x/sys/unix"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// A folder's permissions let an account in by the first of its owner's,
// group's and others' bits that apply to it, as the kernel picks them.
func TestPermitted(t *testing.T) {
	const owner, group, other = 501, 20, 502
	for _, tc := range []struct {
		name string
		mode uint32
		euid uint32
		gids []uint32
		want bool
	}{
		{"the owner, by its bits", 0o700, owner, nil, true},
		{"the owner, shut out by its bits though others may", 0o007, owner, nil, false},
		{"the group, by its bits", 0o050, other, []uint32{group}, true},
		{"the group, shut out by its bits though others may", 0o705, other, []uint32{group}, false},
		{"another account, by others' bits", 0o005, other, nil, true},
		{"another account, without search", 0o004, other, nil, false},
		{"root", 0, 0, nil, true},
	} {
		if got := permitted(tc.mode, owner, group, tc.euid, tc.gids, 4|1); got != tc.want {
			t.Errorf("%s: permitted(%o) = %v, want %v", tc.name, tc.mode, got, tc.want)
		}
	}
}

// A folder refused as EPERM, although its permissions let the homestead
// account in, is one macOS keeps from it: its share needs Full Disk Access,
// in a few words that name its node. Refused as EACCES, it is one the
// account can't read.
func TestFolderKeptByPrivacy(t *testing.T) {
	dir := t.TempDir()
	err := reachError(dir, &fs.PathError{Op: "open", Path: dir, Err: unix.EPERM})
	if !errors.Is(err, errFullDiskAccess) || ProblemOf(err) != pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_FULL_DISK_ACCESS {
		t.Errorf("reachError of EPERM on a folder the account may read = %v; want %v", err, errFullDiskAccess)
	}
	if got := folderProblem("hub1", err, "can't check the folder").Error(); got != "needs Full Disk Access on hub1" {
		t.Errorf("its words = %q, want \"needs Full Disk Access on hub1\"", got)
	}
	if err := reachError(dir, &fs.PathError{Op: "open", Path: dir, Err: unix.EACCES}); !errors.Is(err, errCantRead) {
		t.Errorf("reachError of EACCES = %v; want %v", err, errCantRead)
	}
}
