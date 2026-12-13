package storage

import (
	"errors"
	"slices"

	"golang.org/x/sys/unix"
)

// keptByPrivacy reports whether err, an error of opening or listing dir, is
// macOS's privacy protection keeping the homestead account from it, as it
// keeps a process without Full Disk Access from Desktop, Documents,
// Downloads, iCloud, and external and network volumes: EPERM, where dir's
// permissions let the account read and search it. A folder whose
// permissions can't be read isn't told so: err stands.
func keptByPrivacy(dir string, err error) bool {
	if !errors.Is(err, unix.EPERM) {
		return false
	}
	var st unix.Stat_t
	if unix.Stat(dir, &st) != nil {
		return false
	}
	groups, err := unix.Getgroups()
	if err != nil {
		return false
	}
	gids := []uint32{uint32(unix.Getegid())}
	for _, g := range groups {
		gids = append(gids, uint32(g))
	}
	return permitted(uint32(st.Mode), st.Uid, st.Gid, uint32(unix.Geteuid()), gids, 4|1)
}

// permitted reports whether mode, the mode bits of a file whose owner is
// uid and group gid, lets an account, euid, in the groups gids, use it as
// want asks, of read (4), write (2) and execute or search (1), by its
// owner's, its group's or its others' bits, whichever apply first, as the
// kernel picks them; root uses any.
func permitted(mode, uid, gid, euid uint32, gids []uint32, want uint32) bool {
	switch {
	case euid == 0:
		return true
	case euid == uid:
		return mode>>6&want == want
	case slices.Contains(gids, gid):
		return mode>>3&want == want
	}
	return mode&want == want
}
