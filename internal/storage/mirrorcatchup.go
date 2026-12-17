package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"slices"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/transport"
)

// Catching up by comparison: a copy of a Synced folder that differs from its
// owner's, or that lacks calls the owner's log no longer keeps, is made the
// same as the owner's copy, and then takes the owner's stream from the
// position it then holds. So is a new owner's copy that its previous
// owner's log can't bring up to date (takeOver). The copy is partial
// (copyPartial) from before the comparison's first change until it is done.
//
// The copy that catches up compares itself with a copy the owner's daemon
// reads (MirrorServer): the owner's listing, of each entry's type, mode,
// size and time; and, of each file whose size or time differs, the SHA-256
// of its blocks of 1 MiB. It copies the blocks that differ, removes what the
// owner's copy no longer has, and gives each file it took the owner's mode
// and time, so that the next comparison passes over the files that haven't
// changed since. Outside a hold, a file takes the owner's time only once
// that time had settled as the owner listed it (settledAfter): a write the
// owner makes after the copy read the file then moves the time on, however
// coarse the clock that stamps it, so the next round compares the file
// again. Rounds repeat until fewer than fewDifferences differ, or
// catchUpRounds have run, as the owner's container goes on changing its
// copy. Then the final pass holds the owner's changing calls (Hold), takes
// a last round, and holds them again, to find that the owner's position
// didn't move: if it did, as when the hold of maxHold ran out before the
// round was done, the final pass is taken again, and after finalPassTries
// in a row, again after a rest of finalPassRest that holds nothing.

const (
	// catchUpBlockBytes is the size of the blocks of a file that are
	// compared, and copied, whole.
	catchUpBlockBytes = 1 << 20
	// fewDifferences is how few differences a round of the comparison
	// leaves for the final pass to take under a hold.
	fewDifferences = 8
	// catchUpRounds is the most rounds before the final pass.
	catchUpRounds = 3
	// maxHold is the longest the owner holds its changing calls for a
	// final pass.
	maxHold = 2 * time.Second
	// finalPassTries is how many final passes in a row may run out of
	// time before the catch-up rests for finalPassRest, holding nothing:
	// the owner's calls are then held at most about 6 s a minute.
	finalPassTries = 3
	finalPassRest  = time.Minute
	// listingBatch and blocksBatch are how many entries, or blocks'
	// hashes, each response of a Listing or Blocks stream holds at most.
	listingBatch = 1024
	blocksBatch  = 1024
	// settledAfter is how long before the owner listed a file its time
	// must be for a catch-up to take that time outside a hold: a file
	// system stamps writes with a clock of coarse ticks, of several
	// milliseconds, so a write within one tick of the listing may leave
	// the file's time as it was.
	settledAfter = time.Second
)

// listCopy sends every entry of the copy in root to send, in batches of
// listingBatch, with the time as the batch's first entry was about to be
// read: the folder itself first, then each folder before what it holds. An
// entry that goes as it is read is passed over: the copy is read as its
// owner's container changes it. The time is the system's, by which the file
// system stamps the files' times, whatever clock the caller keeps.
func listCopy(root *os.Root, send func(entries []*pb.MirrorEntry, began time.Time) error) error {
	var batch []*pb.MirrorEntry
	var began time.Time
	err := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			began = time.Now()
		}
		info, err := root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		a := attrOf(info)
		e := &pb.MirrorEntry{Path: p, Mode: a.GetMode(), Ino: a.GetIno()}
		switch {
		case info.Mode().IsRegular():
			e.Size, e.MtimeUnixNano = a.GetSize(), a.GetMtimeUnixNano()
		case info.Mode()&fs.ModeSymlink != 0:
			if e.Target, err = root.Readlink(p); errors.Is(err, fs.ErrNotExist) {
				return nil
			} else if err != nil {
				return err
			}
		}
		if batch = append(batch, e); len(batch) == listingBatch {
			err, batch = send(batch, began), nil
		}
		return err
	})
	if err == nil && len(batch) > 0 {
		err = send(batch, began)
	}
	return err
}

// openCopyFile opens the regular file at p in the copy in root, to read: a
// p that isn't a clean path in the copy is InvalidArgument, a file no longer
// there, or whose folder no longer is one, NotFound, and one that is no
// regular file FailedPrecondition.
func openCopyFile(root *os.Root, p string) (*os.File, error) {
	if !fs.ValidPath(p) || p == "." {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "storage: %q is no clean path in the folder", p)
	}
	f, err := root.Open(p)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, connect.Errorf(connect.CodeNotFound, "storage: no file %s", p)
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = connect.Errorf(connect.CodeFailedPrecondition, "storage: %s is no regular file", p)
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

// hashBlocks sends the SHA-256 of each block of f, in order, to send, in
// batches of blocksBatch, until ctx ends.
func hashBlocks(ctx context.Context, f *os.File, send func([][]byte) error) error {
	buf := make([]byte, catchUpBlockBytes)
	var batch [][]byte
	for at := int64(0); ; at += catchUpBlockBytes {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := f.ReadAt(buf, at)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if n == 0 {
			break
		}
		sum := sha256.Sum256(buf[:n])
		if batch = append(batch, sum[:]); len(batch) == blocksBatch {
			if err := send(batch); err != nil {
				return err
			}
			batch = nil
		}
		if n < len(buf) {
			break
		}
	}
	if len(batch) > 0 {
		return send(batch)
	}
	return nil
}

// readBlock returns block of f: fewer bytes for its last, and none past
// its end.
func readBlock(f *os.File, block uint64) ([]byte, error) {
	if block > uint64(1<<63-1)/catchUpBlockBytes {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "storage: block %d is past what a file can hold", block)
	}
	buf := make([]byte, catchUpBlockBytes)
	n, err := f.ReadAt(buf, int64(block)*catchUpBlockBytes)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:n], nil
}

// comparison compares the copy in root with the copy of the Synced folder
// key that from serves, as of generation, which the node that catches up
// holds as current, and copies what differs, keeping time by clock. begin
// is called once, before its first change to the copy: a comparison that
// stops midway leaves the copy of several moments.
type comparison struct {
	ctx        context.Context
	from       pbconnect.MirrorServiceClient
	key        mirrorKey
	generation uint64
	root       *os.Root
	clock      clock.Clock
	log        *slog.Logger
	begin      func() error
	began      bool
	held       bool // the round runs under a hold of the owner's calls
}

// errChangedMeanwhile is a file of the owner's that changed between the
// owner's listing and its reading, outside a hold: the round passes it
// over, and the next takes it.
var errChangedMeanwhile = errors.New("storage: the owner's file changed as it was read")

// meanwhile is err, from reading the owner's file at p. Outside a hold a
// file no longer there (NotFound), or no longer a regular file
// (FailedPrecondition), changed meanwhile (errChangedMeanwhile): a copy the
// owner no longer keeps is NotFound too, and the next round's listing says
// so. Under a hold the owner's copy stands still, and err is an error.
func (c *comparison) meanwhile(p string, err error) error {
	cerr, ok := errors.AsType[*connect.Error](err)
	if c.held || !ok || !cerr.IsRemote() || (cerr.Code() != connect.CodeNotFound && cerr.Code() != connect.CodeFailedPrecondition) {
		return err
	}
	return fmt.Errorf("%w: %s: %w", errChangedMeanwhile, p, err)
}

// catchUp makes the copy the same as from's (see above), and returns the
// position from's copy held as the two were the same, and the files its
// container had open to write then: by the owner's handle, each one's path
// in the copy, which a file open with no name lacks.
func (c *comparison) catchUp() (*pb.MirrorHold, map[uint64]string, error) {
	for range catchUpRounds {
		differences, _, err := c.round()
		if err != nil {
			return nil, nil, err
		}
		if differences < fewDifferences {
			break
		}
	}
	for ranOut := 1; ; ranOut++ {
		held, open, err := c.finalPass()
		if err != nil || held != nil {
			return held, open, err
		}
		if ranOut < finalPassTries {
			continue
		}
		c.log.Info("storage: a Synced folder's catch-up rests: its final pass ran out of time, holding the owner's calls, several times in a row",
			"passes", ranOut, "rest", finalPassRest)
		select {
		case <-c.ctx.Done():
			return nil, nil, c.ctx.Err()
		case <-c.clock.After(finalPassRest):
		}
		ranOut = 0
	}
}

// finalPass takes a round while the owner's changing calls are held (Hold),
// and returns the position the owner's copy held, and the files its
// container had open to write, by handle, at their paths in the copy; or
// none, if the owner's copy moved on before the round was done, as when the
// hold ran out.
func (c *comparison) finalPass() (*pb.MirrorHold, map[uint64]string, error) {
	held, release, err := c.hold()
	if err != nil {
		return nil, nil, err
	}
	defer release()
	c.held = true
	_, names, err := c.round()
	c.held = false
	if err != nil {
		return nil, nil, err
	}
	after, releaseAfter, err := c.hold()
	if err != nil {
		return nil, nil, err
	}
	releaseAfter()
	if !samePosition(held, after) {
		return nil, nil, nil
	}
	open := map[uint64]string{}
	for _, h := range held.GetHandles() {
		if p, ok := names[h.GetIno()]; ok {
			open[h.GetHandle()] = p
		}
	}
	return held, open, nil
}

// samePosition reports whether a and b, two holds of a copy, hold it at one
// position.
func samePosition(a, b *pb.MirrorHold) bool {
	return a.GetOwnerId() == b.GetOwnerId() && a.GetGeneration() == b.GetGeneration() && bytes.Equal(a.GetLogId(), b.GetLogId()) &&
		a.GetLogNumber() == b.GetLogNumber() && a.GetSeq() == b.GetSeq()
}

// hold holds the owner's changing calls, and returns its copy as they find
// it, and what lets them go.
func (c *comparison) hold() (*pb.MirrorHold, func(), error) {
	ctx, cancel := context.WithCancel(c.ctx)
	stream, err := c.from.Hold(ctx, &pb.MirrorServiceHoldRequest{Container: c.key.container, Folder: c.key.folder, Generation: c.generation})
	if err != nil {
		cancel()
		return nil, nil, err
	}
	resp, err := stream.Receive()
	if err != nil {
		cancel()
		return nil, nil, errors.Join(err, stream.Close())
	}
	return proto.CloneOf(resp.GetHeld()), func() { cancel(); _ = stream.Close() }, nil
}

// copyEntry is an entry of the copy that catches up, as lstat gives it.
type copyEntry struct {
	mode  uint32 // type and permission bits
	size  uint64
	mtime int64
	ino   uint64
	nlink uint32
}

func (e copyEntry) kind() uint32 { return e.mode & syscall.S_IFMT }

// round takes one round of the comparison: it removes what the owner's
// copy, as listed, doesn't have, and makes and copies what differs. It
// returns how many differences it found: each entry removed or made, block
// copied, and mode, size or time set. It returns too the path, in the copy,
// of each file of the owner's by its inode number on the owner's disk.
func (c *comparison) round() (differences int, names map[uint64]string, err error) {
	theirs, settled, err := c.listing()
	if err != nil {
		return 0, nil, err
	}
	ours, err := c.walk()
	if err != nil {
		return 0, nil, err
	}
	if !c.began {
		if err := c.begin(); err != nil {
			return 0, nil, err
		}
		c.began = true
	}
	byPath := make(map[string]*pb.MirrorEntry, len(theirs))
	names = map[uint64]string{} // the first path of each of their files
	for _, e := range theirs {
		byPath[e.GetPath()] = e
		if e.GetMode()&syscall.S_IFMT == syscall.S_IFREG {
			if _, ok := names[e.GetIno()]; !ok {
				names[e.GetIno()] = e.GetPath()
			}
		}
	}
	// A folder of ours, the copy's own too, is written in, or removed
	// from, only with its owner's write and search bits: the files are the
	// account's own. Each gets its owner's mode back at the end.
	self, err := c.root.Lstat(".")
	if err != nil {
		return 0, nil, err
	}
	if err := c.writable(".", attrOf(self).GetMode()); err != nil {
		return 0, nil, err
	}
	for p, e := range ours {
		if e.kind() == syscall.S_IFDIR {
			if err := c.writable(p, e.mode); err != nil {
				return 0, nil, err
			}
		}
	}
	removed, err := c.removeUnwanted(ours, byPath)
	if err != nil {
		return 0, nil, err
	}
	differences += removed
	for _, e := range theirs {
		n, err := c.make(e, ours, names, c.held || settled[e.GetPath()])
		if err != nil {
			return 0, nil, fmt.Errorf("storage: catch up %s: %w", e.GetPath(), err)
		}
		differences += n
	}
	for _, e := range slices.Backward(theirs) {
		if e.GetMode()&syscall.S_IFMT != syscall.S_IFDIR {
			continue
		}
		info, err := c.root.Lstat(e.GetPath())
		if err != nil {
			return 0, nil, err
		}
		if attrOf(info).GetMode()&0o1777 != e.GetMode()&0o1777 {
			if err := c.root.Chmod(e.GetPath(), fileMode(e.GetMode())); err != nil {
				return 0, nil, err
			}
		}
	}
	return differences, names, nil
}

// writable gives the folder of ours at p, of mode, its owner's write and
// search bits, if it lacks them.
func (c *comparison) writable(p string, mode uint32) error {
	if mode&0o700 == 0o700 {
		return nil
	}
	return c.root.Chmod(p, fileMode(mode|0o700))
}

// listing returns the owner's listing, checked: every path is clean, once,
// after its folder, and every entry a folder, file or symbolic link. It
// returns too, by path, whether the time of each file had settled as the
// owner listed it (settledAfter).
func (c *comparison) listing() (out []*pb.MirrorEntry, settled map[string]bool, err error) {
	stream, err := c.from.Listing(c.ctx, &pb.MirrorServiceListingRequest{Container: c.key.container, Folder: c.key.folder, Generation: c.generation})
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = stream.Close() }()
	seen, folders := map[string]bool{}, map[string]bool{}
	settled = map[string]bool{}
	for {
		resp, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		for _, e := range resp.GetEntries() {
			p := e.GetPath()
			switch kind := e.GetMode() & syscall.S_IFMT; {
			case !fs.ValidPath(p) || (len(out) == 0) != (p == "."):
				return nil, nil, fmt.Errorf("storage: the owner's listing names %q where %s goes", p, map[bool]string{true: "the folder", false: "an entry in it"}[len(out) == 0])
			case seen[p]:
				return nil, nil, fmt.Errorf("storage: the owner's listing names %s twice", p)
			case p != "." && !folders[path.Dir(p)]:
				return nil, nil, fmt.Errorf("storage: the owner's listing names %s before its folder", p)
			case kind == syscall.S_IFDIR:
				folders[p] = true
			case kind != syscall.S_IFREG && kind != syscall.S_IFLNK:
				return nil, nil, fmt.Errorf("storage: the owner's copy holds %s, of mode %#o, which is no file, folder or symbolic link", p, e.GetMode())
			case p == ".":
				return nil, nil, errors.New("storage: the owner's folder is no folder")
			case kind == syscall.S_IFREG:
				settled[p] = resp.GetListedUnixNano()-e.GetMtimeUnixNano() >= int64(settledAfter)
			}
			seen[p] = true
			out = append(out, e)
		}
	}
	if len(out) == 0 {
		return nil, nil, errors.New("storage: the owner's listing is empty")
	}
	return out, settled, nil
}

// walk returns every entry of the copy, by path, but the folder itself.
func (c *comparison) walk() (map[string]copyEntry, error) {
	out := map[string]copyEntry{}
	err := fs.WalkDir(c.root.FS(), ".", func(p string, _ fs.DirEntry, err error) error {
		if err == nil {
			err = c.ctx.Err()
		}
		if err != nil || p == "." {
			return err
		}
		info, err := c.root.Lstat(p)
		if err != nil {
			return err
		}
		a := attrOf(info)
		out[p] = copyEntry{mode: a.GetMode(), size: a.GetSize(), mtime: a.GetMtimeUnixNano(), ino: a.GetIno(), nlink: a.GetNlink()}
		return nil
	})
	return out, err
}

// removeUnwanted removes each entry of ours that theirs, the owner's
// listing by path, doesn't have, or has as another type, and each name of
// a file of ours under several names that aren't the names of one file of
// theirs: it is made again. It returns how many it removed, of those whose
// folder stays.
func (c *comparison) removeUnwanted(ours map[string]copyEntry, theirs map[string]*pb.MirrorEntry) (int, error) {
	linked := map[uint64][]string{} // our names of each file of ours under several
	for p, e := range ours {
		if e.kind() == syscall.S_IFREG && e.nlink > 1 {
			linked[e.ino] = append(linked[e.ino], p)
		}
	}
	var unwanted []string
	for p, e := range ours {
		t, ok := theirs[p]
		switch {
		case !ok || t.GetMode()&syscall.S_IFMT != e.kind():
			unwanted = append(unwanted, p)
		case e.kind() == syscall.S_IFREG && e.nlink > 1 && !sameNames(linked[e.ino], t.GetIno(), theirs):
			unwanted = append(unwanted, p)
		}
	}
	gone := map[string]bool{}
	for _, p := range unwanted {
		gone[p] = true
	}
	removed := 0
	for p := range ours {
		if err := c.ctx.Err(); err != nil {
			return 0, err
		}
		switch {
		case underAny(p, gone):
			delete(ours, p)
		case gone[p]:
			if err := c.root.RemoveAll(p); err != nil {
				return 0, err
			}
			delete(ours, p)
			removed++
		}
	}
	return removed, nil
}

// underAny reports whether a folder that holds p, but the copy itself, is
// one of folders.
func underAny(p string, folders map[string]bool) bool {
	for d := path.Dir(p); d != "."; d = path.Dir(d) {
		if folders[d] {
			return true
		}
	}
	return false
}

// sameNames reports whether names, the names of one file of ours, are the
// names of the file whose inode number on the owner's disk is ino, by
// theirs, the owner's listing by path.
func sameNames(names []string, ino uint64, theirs map[string]*pb.MirrorEntry) bool {
	count := 0
	for _, e := range theirs {
		if e.GetMode()&syscall.S_IFMT == syscall.S_IFREG && e.GetIno() == ino {
			count++
		}
	}
	return count == len(names) && !slices.ContainsFunc(names, func(p string) bool {
		t, ok := theirs[p]
		return !ok || t.GetIno() != ino
	})
}

// make makes e, an entry of the owner's, in the copy, as ours, the copy's
// entries by path, has it or not, and returns how many differences it
// found. A file of the owner's under several names is linked under each
// but the first, names[e.ino]. A file takes e's time only if adopt says
// so; one that changed meanwhile counts as a difference, and keeps its own
// mode and time. Either way, the next round compares it again. It is in the
// copy all the same (file), so its other names link to it.
func (c *comparison) make(e *pb.MirrorEntry, ours map[string]copyEntry, names map[uint64]string, adopt bool) (int, error) {
	p := e.GetPath()
	o, ok := ours[p]
	switch e.GetMode() & syscall.S_IFMT {
	case syscall.S_IFDIR:
		if p == "." || ok {
			return 0, nil
		}
		return 1, c.root.Mkdir(p, 0o700)
	case syscall.S_IFLNK:
		if ok {
			target, err := c.root.Readlink(p)
			if err != nil || target == e.GetTarget() {
				return 0, err
			}
			if err := c.root.Remove(p); err != nil {
				return 0, err
			}
		}
		return 1, c.root.Symlink(e.GetTarget(), p)
	}
	if first := names[e.GetIno()]; first != p {
		return c.link(first, p, ok)
	}
	differences, err := c.file(e, o, ok)
	if errors.Is(err, errChangedMeanwhile) {
		c.log.Debug("storage: a catch-up passes over a file that changed as it read it", "container", c.key.container, "folder", c.key.folder, "path", p, "err", err)
		return 1, nil
	}
	if err != nil {
		return 0, err
	}
	info, err := c.root.Lstat(p)
	if err != nil {
		return 0, err
	}
	if attrOf(info).GetMode()&0o1777 != e.GetMode()&0o1777 {
		differences++
		if err := c.root.Chmod(p, fileMode(e.GetMode())); err != nil {
			return 0, err
		}
	}
	if adopt && attrOf(info).GetMtimeUnixNano() != e.GetMtimeUnixNano() {
		if err := c.root.Chtimes(p, time.Time{}, time.Unix(0, e.GetMtimeUnixNano())); err != nil {
			return 0, err
		}
	}
	return differences, nil
}

// link makes p, which is there if present, a name of the file of the copy
// at first, unless it is already, and reports whether it made it.
func (c *comparison) link(first, p string, present bool) (int, error) {
	if present {
		a, err := c.root.Lstat(first)
		if err != nil {
			return 0, err
		}
		b, err := c.root.Lstat(p)
		if err != nil {
			return 0, err
		}
		if attrOf(a).GetIno() == attrOf(b).GetIno() {
			return 0, nil
		}
		if err := c.root.Remove(p); err != nil {
			return 0, err
		}
	}
	return 1, c.root.Link(first, p)
}

// file makes the copy's file at e's path hold what the owner's does: its
// blocks that differ, by their SHA-256, are copied, and it is cut to the
// owner's size. One of the owner's size and time is taken as it is. It
// returns how many differences it found.
func (c *comparison) file(e *pb.MirrorEntry, ours copyEntry, present bool) (int, error) {
	p := e.GetPath()
	if present && ours.size == e.GetSize() && ours.mtime == e.GetMtimeUnixNano() {
		return 0, nil
	}
	if present && ours.mode&0o200 == 0 {
		if err := c.root.Chmod(p, fileMode(ours.mode|0o200)); err != nil {
			return 0, err
		}
	}
	var theirs [][]byte
	if present && ours.size > 0 {
		var err error
		if theirs, err = c.blocks(p); err != nil {
			return 0, c.meanwhile(p, err)
		}
	}
	f, err := c.root.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return 0, err
	}
	differences, err := c.copyBlocks(f, e, theirs, ours.size)
	if err == nil && (!present || ours.size != e.GetSize()) {
		differences++
		err = f.Truncate(int64(e.GetSize()))
	}
	return differences, errors.Join(err, f.Close())
}

// copyBlocks writes into f, the copy's file of e's, which holds size bytes,
// each block of the owner's that differs from f's: by theirs, the SHA-256
// of the owner's blocks, where it has one. It returns how many it wrote.
func (c *comparison) copyBlocks(f *os.File, e *pb.MirrorEntry, theirs [][]byte, size uint64) (int, error) {
	copied := 0
	buf := make([]byte, catchUpBlockBytes)
	for block := uint64(0); block*catchUpBlockBytes < e.GetSize(); block++ {
		if err := c.ctx.Err(); err != nil {
			return 0, err
		}
		at := int64(block) * catchUpBlockBytes
		if block < uint64(len(theirs)) && uint64(at) < size {
			n, err := f.ReadAt(buf, at)
			if err != nil && !errors.Is(err, io.EOF) {
				return 0, err
			}
			if sum := sha256.Sum256(buf[:n]); bytes.Equal(sum[:], theirs[block]) {
				continue
			}
		}
		resp, err := c.from.Read(c.ctx, &pb.MirrorServiceReadRequest{Container: c.key.container, Folder: c.key.folder, Path: e.GetPath(), Block: block})
		if err != nil {
			return 0, c.meanwhile(e.GetPath(), err)
		}
		if got, want := uint64(len(resp.GetData())), min(catchUpBlockBytes, e.GetSize()-uint64(at)); got != want {
			err := fmt.Errorf("storage: block %d of the owner's %s holds %d bytes, not the %d its listed size of %d gives", block, e.GetPath(), got, want, e.GetSize())
			if !c.held {
				err = fmt.Errorf("%w: %w", errChangedMeanwhile, err)
			}
			return 0, err
		}
		if _, err := f.WriteAt(resp.GetData(), at); err != nil {
			return 0, err
		}
		copied++
	}
	return copied, nil
}

// blocks returns the SHA-256 of each block of the owner's file at p.
func (c *comparison) blocks(p string) ([][]byte, error) {
	stream, err := c.from.Blocks(c.ctx, &pb.MirrorServiceBlocksRequest{Container: c.key.container, Folder: c.key.folder, Path: p})
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.Close() }()
	var out [][]byte
	for {
		resp, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		for _, sum := range resp.GetSha256() {
			if len(sum) != sha256.Size {
				return nil, fmt.Errorf("storage: a block of the owner's %s has a SHA-256 of %d bytes", p, len(sum))
			}
			out = append(out, sum)
		}
	}
}

// reader returns the copy of folder in container, and its container by the
// view, if the calling node may read it: the view lists it, and the caller
// is a node of its list.
func (s *MirrorServer) reader(ctx context.Context, container, folder string) (mirrorKey, MirroredContainer, error) {
	node, err := caller(ctx)
	if err != nil {
		return mirrorKey{}, MirroredContainer{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	mc, ok := s.view[container]
	switch {
	case s.closed:
		return mirrorKey{}, MirroredContainer{}, connect.NewError(connect.CodeUnavailable, "storage: this node is stopping")
	case !ok || !slices.Contains(mc.Folders, folder):
		return mirrorKey{}, MirroredContainer{}, connect.Errorf(connect.CodeNotFound, "storage: this node keeps no copy of %s in %s", folder, container)
	case !slices.Contains(mc.Nodes, node):
		return mirrorKey{}, MirroredContainer{}, connect.Errorf(connect.CodePermissionDenied, "storage: node %s is no node of the list of %s", node, container)
	}
	return mirrorKey{container: container, folder: folder}, mc, nil
}

// current is reader, for a caller that holds generation as the container's
// current: this node must too. While it holds an older one, its own
// container may still run; while it holds a newer one, the caller's copy
// is no longer the one to bring up to date.
func (s *MirrorServer) current(ctx context.Context, container, folder string, generation uint64) (mirrorKey, MirroredContainer, error) {
	key, mc, err := s.reader(ctx, container, folder)
	if err == nil && mc.Generation != generation {
		err = connect.Errorf(connect.CodeUnavailable, "storage: this node holds generation %d of %s as current, not %d", mc.Generation, container, generation)
	}
	return key, mc, err
}

// source is current, for a copy another compares itself with. Of a copy
// this node keeps for another, it returns the position (keptPosition):
// one the storage-client still has open, as while the container stops
// here, is Unavailable, and one a comparison left partly copied is
// FailedPrecondition. A copy this node owns is its storage-client's.
func (s *MirrorServer) source(ctx context.Context, container, folder string, generation uint64) (mirrorKey, MirroredContainer, copyPosition, error) {
	key, mc, err := s.current(ctx, container, folder, generation)
	if err != nil || mc.Owner == s.cfg.Self {
		return key, mc, copyPosition{}, err
	}
	pos, err := s.keptPosition(key)
	if err == nil && pos.state == copyPartial {
		err = connect.Errorf(connect.CodeFailedPrecondition, "storage: this node's copy of %s in %s is incomplete: a comparison left it partly copied", folder, container)
	}
	return key, mc, pos, err
}

// openRead opens this node's copy key, to read: one not made yet is
// NotFound.
func (s *MirrorServer) openRead(key mirrorKey) (*os.Root, error) {
	root, err := os.OpenRoot(nodefiles.SyncedFolder(s.cfg.Dir, key.container, key.folder))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, connect.Errorf(connect.CodeNotFound, "storage: this node holds no copy of %s in %s yet", key.folder, key.container)
	}
	return root, err
}

// Listing streams every entry of this node's copy of a Synced folder, as
// peer.proto states.
func (s *MirrorServer) Listing(ctx context.Context, req *pb.MirrorServiceListingRequest, stream pbconnect.MirrorServiceListingServerStream) error {
	key, _, _, err := s.source(ctx, req.GetContainer(), req.GetFolder(), req.GetGeneration())
	if err != nil {
		return err
	}
	root, err := s.openRead(key)
	if err != nil {
		return err
	}
	defer root.Close()
	return listCopy(root, func(entries []*pb.MirrorEntry, began time.Time) error {
		return stream.Send(&pb.MirrorServiceListingResponse{Entries: entries, ListedUnixNano: began.UnixNano()})
	})
}

// Blocks streams the SHA-256 of each block of a file of this node's copy
// of a Synced folder, as peer.proto states.
func (s *MirrorServer) Blocks(ctx context.Context, req *pb.MirrorServiceBlocksRequest, stream pbconnect.MirrorServiceBlocksServerStream) error {
	f, err := s.openFile(ctx, req.GetContainer(), req.GetFolder(), req.GetPath())
	if err != nil {
		return err
	}
	defer f.Close()
	return hashBlocks(ctx, f, func(sums [][]byte) error {
		return stream.Send(&pb.MirrorServiceBlocksResponse{Sha256: sums})
	})
}

// Read returns a block of a file of this node's copy of a Synced folder, as
// peer.proto states.
func (s *MirrorServer) Read(ctx context.Context, req *pb.MirrorServiceReadRequest) (*pb.MirrorServiceReadResponse, error) {
	f, err := s.openFile(ctx, req.GetContainer(), req.GetFolder(), req.GetPath())
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := readBlock(f, req.GetBlock())
	if err != nil {
		return nil, err
	}
	return &pb.MirrorServiceReadResponse{Data: data}, nil
}

// openFile opens the regular file at p in this node's copy of folder in
// container, to read, if the calling node may (reader).
func (s *MirrorServer) openFile(ctx context.Context, container, folder, p string) (*os.File, error) {
	key, _, err := s.reader(ctx, container, folder)
	if err != nil {
		return nil, err
	}
	root, err := s.openRead(key)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return openCopyFile(root, p)
}

// Hold holds the changing calls of this node's copy of a Synced folder, as
// peer.proto states: of one this node owns, through its config's Hold; of
// one it keeps for another, it answers with its position alone.
func (s *MirrorServer) Hold(ctx context.Context, req *pb.MirrorServiceHoldRequest, stream pbconnect.MirrorServiceHoldServerStream) error {
	key, mc, pos, err := s.source(ctx, req.GetContainer(), req.GetFolder(), req.GetGeneration())
	if err != nil {
		return err
	}
	if mc.Owner == s.cfg.Self {
		return s.holdOwn(ctx, key, stream)
	}
	return stream.Send(&pb.MirrorServiceHoldResponse{Held: heldOf(pos)})
}

// holdOwn holds the changing calls of the copy key, which this node owns,
// through its config's Hold, until ctx ends or the hold lets them go. A
// hold that fails is Unavailable; the stream's own failure is as it is.
func (s *MirrorServer) holdOwn(ctx context.Context, key mirrorKey, stream pbconnect.MirrorServiceHoldServerStream) error {
	var sendErr error
	err := s.cfg.Hold(ctx, key.container, key.folder, func(held *pb.MirrorHold) error {
		sendErr = stream.Send(&pb.MirrorServiceHoldResponse{Held: held})
		return sendErr
	})
	switch {
	case sendErr != nil:
		return sendErr
	case err != nil:
		return connect.Errorf(connect.CodeUnavailable, "storage: this node's copy of %s in %s can't be held now: %v", key.folder, key.container, err)
	}
	return nil
}

// ClientHold is the Hold of a MirrorConfig whose node's storage-client
// holds the copies in charge, as it mounts them: it asks local, the
// storage-client, to hold them (StorageClientService.Hold), and relays
// what it sends.
func ClientHold(local pbconnect.StorageClientServiceClient) func(ctx context.Context, container, folder string, send func(*pb.MirrorHold) error) error {
	return func(ctx context.Context, container, folder string, send func(*pb.MirrorHold) error) error {
		stream, err := local.Hold(ctx, &pb.StorageClientServiceHoldRequest{Container: container, Path: folder})
		if err != nil {
			return err
		}
		defer func() { _ = stream.Close() }()
		resp, err := stream.Receive()
		if err != nil {
			return err
		}
		if err := send(resp.GetHeld()); err != nil {
			return err
		}
		if _, err := stream.Receive(); !errors.Is(err, io.EOF) && ctx.Err() == nil {
			return err
		}
		return nil
	}
}

// keptPosition returns the position of the copy key, which this node keeps
// for another: of a copy open, as of its last call; of any other, as its
// position file holds it. One the storage-client has open is Unavailable.
func (s *MirrorServer) keptPosition(key mirrorKey) (copyPosition, error) {
	s.mu.Lock()
	c := s.copies[key]
	s.mu.Unlock()
	if c != nil {
		return c.position(), nil
	}
	pos, err := readPosition(nodefiles.SyncedLog(s.cfg.Dir, key.container, key.folder))
	if errors.Is(err, errCopyInUse) {
		return copyPosition{}, connect.Errorf(connect.CodeUnavailable, "storage: the copy of %s in %s is still in use on this node", key.folder, key.container)
	}
	return pos, err
}

// heldOf is pos as a Hold answers with it.
func heldOf(pos copyPosition) *pb.MirrorHold {
	held := &pb.MirrorHold{Generation: pos.generation, LogNumber: pos.logNumber, Seq: pos.seq}
	if pos.held() {
		held.OwnerId, held.LogId = pos.owner.String(), pos.log[:]
	}
	return held
}

// positionOf is the position held names, of a copy that holds what held's
// does: clean.
func positionOf(held *pb.MirrorHold) (copyPosition, error) {
	pos := copyPosition{generation: held.GetGeneration(), logNumber: held.GetLogNumber(), seq: held.GetSeq(), state: copyClean}
	if held.GetOwnerId() == "" {
		return pos, nil
	}
	var err error
	if pos.owner, err = uuid.Parse(held.GetOwnerId()); err != nil {
		return copyPosition{}, fmt.Errorf("storage: the owner's copy names its owner %q: %w", held.GetOwnerId(), err)
	}
	if pos.log, err = uuid.FromBytes(held.GetLogId()); err != nil {
		return copyPosition{}, fmt.Errorf("storage: the owner's copy names its log %x: %w", held.GetLogId(), err)
	}
	return pos, nil
}

// startCatchUp starts c's catch-up from its owner (runCatchUp), unless one
// runs, or c ended. It ends as c does.
func (s *MirrorServer) startCatchUp(c *mirrorCopy) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil || c.catching {
		return
	}
	addr, ok := s.cfg.AddressOf(c.owner)
	if !ok {
		c.catchUpFailed(fmt.Errorf("storage: no address is known for node %s, the owner", c.owner))
		return
	}
	from := newMirrorClient(s.cfg.Nodes, "https://"+addr)
	ctx := transport.WithPeer(c.ctx, c.owner)
	caughtUp := make(chan struct{})
	c.catching, c.caughtUp = true, caughtUp
	c.catchingUp.Store(true)
	go func() {
		defer close(caughtUp)
		c.runCatchUp(ctx, from)
	}()
}

// runCatchUp catches the copy up from from, its owner's MirrorService
// (catchUp), and logs how it went.
func (c *mirrorCopy) runCatchUp(ctx context.Context, from pbconnect.MirrorServiceClient) {
	c.log.Info("storage: a Synced folder's copy catches up from its owner", "owner", c.owner)
	err := c.catchUp(ctx, from)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.catching = false
	c.catchingUp.Store(false)
	switch {
	case err == nil:
		c.failed = ""
		c.log.Info("storage: a Synced folder's copy caught up with its owner's", "seq", c.pos.seq)
	case c.ctx.Err() == nil:
		c.catchUpFailed(err)
	}
}

// catchUpFailed logs why a catch-up failed, unless it is why the last
// failed. c.mu is held.
func (c *mirrorCopy) catchUpFailed(err error) {
	if err.Error() != c.failed {
		c.failed = err.Error()
		c.log.Warn("storage: a Synced folder's copy couldn't catch up: it tries again as its owner calls", "err", err)
	}
}

// catchUp makes the copy the same as its owner's, which from serves
// (comparison), and gives it the position the owner's then held, clean,
// with the files the owner's container had open to write opened on it,
// under the owner's handles. The log this node kept as the folder's owner,
// if it was, goes: it is of no use now. The copy is partial from before the
// comparison's first change until then: one whose catch-up stops midway,
// or whose node does, catches up again.
func (c *mirrorCopy) catchUp(ctx context.Context, from pbconnect.MirrorServiceClient) error {
	c.mu.Lock()
	err := c.releaseAll()
	c.mu.Unlock()
	if err != nil {
		return err
	}
	compare := &comparison{ctx: ctx, from: from, key: c.key, generation: c.generation, root: c.folder.root, clock: c.clock, log: c.log, begin: c.setPartial}
	held, open, err := compare.catchUp()
	if err != nil {
		return err
	}
	pos, err := positionOf(held)
	if err != nil {
		return err
	}
	if pos.owner != c.owner || pos.generation != c.generation {
		return fmt.Errorf("storage: the owner's copy holds node %s's calls of generation %d, not node %s's of generation %d", pos.owner, pos.generation, c.owner, c.generation)
	}
	if err := syncFolder(c.folder); err != nil {
		return err
	}
	if err := removeMirrorLog(c.logDir); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return errors.New("storage: the copy closed as it caught up")
	}
	if err := c.place.save(pos); err != nil {
		return err
	}
	c.pos = pos
	shown := pos
	c.shown.Store(&shown)
	for _, h := range held.GetHandles() {
		p, ok := open[h.GetHandle()]
		if !ok {
			continue
		}
		resp := c.folder.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: p, Flags: &pb.FileOpenFlags{Write: true, Append: h.GetAppend()}})
		if errno := syscall.Errno(resp.GetErrno()); errno != 0 {
			c.log.Warn("storage: a file the owner's container has open to write can't be opened on the copy: a write through it makes the copy differ", "path", p, "err", errno)
			continue
		}
		c.handles[h.GetHandle()], c.epoch = resp.GetHandle(), uint32(h.GetHandle()>>32)
	}
	return nil
}

// setPartial marks the copy partial, and saves its position, as a
// comparison begins to change it.
func (c *mirrorCopy) setPartial() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pos.state = copyPartial
	shown := c.pos
	c.shown.Store(&shown)
	c.log.Info("storage: a Synced folder's copy is incomplete until its catch-up is done")
	return c.place.save(c.pos)
}
