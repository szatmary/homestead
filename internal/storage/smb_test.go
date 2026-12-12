package storage

import (
	"context"
	"errors"
	"io"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/cloudsoda/go-smb2"
)

func ntStatus(code uint32) error {
	return &os.PathError{Op: "open", Path: "a", Err: &smb2.ResponseError{Code: code}}
}

func TestShareErrno(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want syscall.Errno
	}{
		{"none", nil, 0},
		{"no such file", &os.PathError{Op: "open", Path: "a", Err: os.ErrNotExist}, syscall.ENOENT},
		{"there already", &os.PathError{Op: "open", Path: "a", Err: os.ErrExist}, syscall.EEXIST},
		{"access denied", &os.PathError{Op: "open", Path: "a", Err: os.ErrPermission}, syscall.EACCES},
		{"the folder's own EPERM", syscall.EPERM, syscall.EPERM},
		{"the folder's own EINVAL", syscall.EINVAL, syscall.EINVAL},
		{"a folder not empty", ntStatus(0xC0000101), syscall.ENOTEMPTY},
		{"not a folder", ntStatus(0xC0000103), syscall.ENOTDIR},
		{"a folder", ntStatus(0xC00000BA), syscall.EISDIR},
		{"in use", ntStatus(0xC0000043), syscall.EBUSY},
		{"disk full", ntStatus(0xC000007F), syscall.ENOSPC},
		{"another status", ntStatus(0xC0000001), syscall.EIO},
		{"a closed connection", &smb2.TransportError{Err: io.EOF}, syscall.EIO},
	} {
		if got := shareErrno(c.err); got != c.want {
			t.Errorf("%s: shareErrno = %v, want %v", c.name, got, c.want)
		}
	}
}

// A connection breaks on a failure the machine didn't answer with, and on a
// session it dropped; never on its answers, or the folder's own errors.
func TestAnswered(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"no such file", &os.PathError{Op: "open", Path: "a", Err: os.ErrNotExist}, true},
		{"a status", ntStatus(0xC0000101), true},
		{"the folder's own EIO", syscall.EIO, true},
		{"a session dropped", ntStatus(statusUserSessionDeleted), false},
		{"a share dropped", ntStatus(statusNetworkNameDeleted), false},
		{"a session expired", ntStatus(statusNetworkSessionExpired), false},
		{"a connection reset", &smb2.TransportError{Err: syscall.ECONNRESET}, false},
		{"a garbled answer", &smb2.InvalidResponseError{Message: "broken"}, false},
		{"no answer in time", context.DeadlineExceeded, false},
	} {
		if got := answered(c.err); got != c.want {
			t.Errorf("%s: answered = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestShareAttr(t *testing.T) {
	mtime := time.Date(2026, 1, 2, 3, 4, 5, 600, time.UTC)
	const (
		readOnly  = 0x01
		directory = 0x10
	)
	file := &smb2.FileStat{LastAccessTime: mtime.Add(time.Hour), LastWriteTime: mtime, ChangeTime: mtime.Add(time.Minute), EndOfFile: 1000, AllocationSize: 4096, FileName: "a"}
	got := shareAttr("movies/a", file)
	if got.GetMode() != syscall.S_IFREG|0o755 || got.GetSize() != 1000 || got.GetBlocks() != 8 || got.GetNlink() != 1 {
		t.Errorf("a file's attributes %v, want mode 0100755, size 1000, 8 blocks, 1 link", got)
	}
	if got.GetMtimeUnixNano() != mtime.UnixNano() || got.GetAtimeUnixNano() != mtime.Add(time.Hour).UnixNano() || got.GetCtimeUnixNano() != mtime.Add(time.Minute).UnixNano() {
		t.Errorf("a file's times %v, want the share's", got)
	}
	if again := shareAttr("movies/a", file); again.GetIno() != got.GetIno() {
		t.Errorf("one path has inodes %d and %d, want one", got.GetIno(), again.GetIno())
	}
	if other := shareAttr("movies/b", file); other.GetIno() == got.GetIno() {
		t.Errorf("two paths share inode %d", got.GetIno())
	}
	dir := &smb2.FileStat{FileAttributes: directory | readOnly, FileName: "a"}
	gotDir := shareAttr("movies/a", dir)
	if gotDir.GetMode() != syscall.S_IFDIR|0o555 {
		t.Errorf("a read-only folder's mode %o, want %o", gotDir.GetMode(), syscall.S_IFDIR|0o555)
	}
	if gotDir.GetIno() == got.GetIno() {
		t.Errorf("a folder at a file's path has the file's inode %d", got.GetIno())
	}
}

func TestShareFolderAt(t *testing.T) {
	for _, c := range []struct{ sub, p, want string }{
		{"", ".", "."},
		{"", "a/b", "a/b"},
		{"movies", ".", "movies"},
		{"movies/new", "a/b", "movies/new/a/b"},
	} {
		f := &shareFolder{sub: c.sub}
		if got, err := f.at(c.p); err != nil || got != c.want {
			t.Errorf("at(%q) in %q = %q, %v; want %q", c.p, c.sub, got, err, c.want)
		}
	}
	if _, err := (&shareFolder{}).at(`a\b`); !errors.Is(err, syscall.EINVAL) {
		t.Errorf(`at("a\b") = %v, want EINVAL`, err)
	}
}
