package storage

import (
	"cmp"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/hostfolder"
	"github.com/szatmary/homestead/internal/transport"
)

// A share's folder picker lists the folders in a folder on the share's
// node (browseFolder), each with whether it can be a share's folder, by
// the rule a share's folder is checked by (hostfolder), read only alone if
// the homestead account can't write in it, and whether the picker may go
// into it. The folder is opened once, and each name in it is
// judged there, not by the folder's path again (hostfolder.Folder).
// Whether the homestead account may read and write a folder is told by its
// permissions (access), not by making a file, as the check as a share is
// saved does: a picker lists a thousand folders, and leaves them as they
// were. A folder of millions of files is read a batch at a time, keeping
// only the first folders by name, and the listing stops once its caller
// gives up.

// maxBrowsed is the most folders a folder picker is shown of one folder.
const maxBrowsed = 1000

// readBatch is how many names a listing reads of a folder at a time.
const readBatch = 256

// browseFolder lists the folders in dir, a folder on this node, absolute
// and clean, as ShareService.Browse states, until ctx ends: ownDirs are the
// directories where this node keeps its own files. A folder in it that
// can't be judged is logged to log.
func browseFolder(ctx context.Context, dir string, ownDirs []string, log *slog.Logger) (*pb.ShareServiceBrowseResponse, error) {
	f, err := hostfolder.Open(dir, ownDirs)
	if err != nil {
		err = openError(dir, err)
		if p := problemOf(err); p != pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_UNSPECIFIED {
			return &pb.ShareServiceBrowseResponse{Unlisted: p}, nil
		}
		return nil, err
	}
	resp, err := listFolders(ctx, f, dir, log)
	return resp, errors.Join(err, f.Close())
}

// listFolders lists the folders in f, the folder at dir, until ctx ends.
func listFolders(ctx context.Context, f *hostfolder.Folder, dir string, log *slog.Logger) (*pb.ShareServiceBrowseResponse, error) {
	st, err := standing(f, ".", f.Refusal)
	if err != nil {
		return nil, err
	}
	if !st.canOpen {
		return &pb.ShareServiceBrowseResponse{Unlisted: st.problem}, nil
	}
	names, err := folderNames(ctx, f, dir, log)
	if err != nil {
		return nil, err
	}
	resp := &pb.ShareServiceBrowseResponse{Problem: st.problem, ReadOnly: st.readOnly, More: len(names) > maxBrowsed}
	for _, name := range names[:min(len(names), maxBrowsed)] {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if r, listed := folderRow(f, dir, name, f.CheckName(name), log); listed {
			resp.Folders = append(resp.Folders, r)
		}
	}
	return resp, nil
}

// folderRow is the row of name, a folder in f, the folder at dir, which
// the rule refuses as refusal, or not, if refusal is nil; not listed if it
// is gone, or changed, since it was read. A folder whose check fails for a
// reason of its own, as a dead network folder's, is one Homestead can't
// read, which is logged.
func folderRow(f *hostfolder.Folder, dir, name string, refusal error, log *slog.Logger) (*pb.ShareBrowseFolder, bool) {
	st, err := standing(f, name, refusal)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, hostfolder.ErrChanged):
		return nil, false
	case err != nil:
		log.Warn("storage: a folder picker can't tell whether a folder can be a share's: it lists it as one Homestead can't read", "folder", filepath.Join(dir, name), "err", err)
		st = folderStanding{problem: pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_READ}
	}
	return &pb.ShareBrowseFolder{Name: name, Problem: st.problem, ReadOnly: st.readOnly, CanOpen: st.canOpen}, true
}

// folderNames returns the first maxBrowsed+1 names, sorted by name, in any
// case, of the folders in f, the folder at dir, and of the symbolic links
// in it that lead to a folder, reading it a batch at a time until ctx
// ends. A link is followed only if its name is among the first so far; one
// that leads nowhere this node can reach is no folder, and one that fails
// otherwise is logged. A name that isn't UTF-8 is left out: no answer can
// carry it, and no share's folder can name it.
func folderNames(ctx context.Context, f *hostfolder.Folder, dir string, log *slog.Logger) ([]string, error) {
	first := &firstNames{}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, readErr := f.ReadDir(readBatch)
		for _, e := range entries {
			isLink := e.Type()&fs.ModeSymlink != 0
			if !utf8.ValidString(e.Name()) || !e.IsDir() && !isLink {
				continue
			}
			n := sortName{key: strings.ToLower(e.Name()), name: e.Name()}
			if len(*first) > maxBrowsed && !n.before((*first)[0]) {
				continue
			}
			if isLink && !leadsToFolder(f, dir, e.Name(), log) {
				continue
			}
			heap.Push(first, n)
			if len(*first) > maxBrowsed+1 {
				heap.Pop(first)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, fmt.Errorf("storage: list %s: %w", dir, readErr)
		}
	}
	slices.SortFunc(*first, func(a, b sortName) int { return a.compare(b) })
	names := make([]string, len(*first))
	for i, n := range *first {
		names[i] = n.name
	}
	return names, nil
}

// leadsToFolder reports whether the symbolic link name, in f, the folder
// at dir, leads to a folder this node can reach. A link that leads nowhere
// for a reason of its own, not as a link to nothing does, is logged.
func leadsToFolder(f *hostfolder.Folder, dir, name string, log *slog.Logger) bool {
	var st unix.Stat_t
	switch err := unix.Fstatat(int(f.Fd()), name, &st, 0); {
	case err == nil:
		return st.Mode&unix.S_IFMT == unix.S_IFDIR
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM), errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
		return false
	default:
		log.Warn("storage: a folder picker leaves out a link it can't follow", "link", filepath.Join(dir, name), "err", err)
		return false
	}
}

// sortName is a name, with key, the name in lower case, which it is sorted
// by first.
type sortName struct{ key, name string }

func (n sortName) compare(o sortName) int {
	return cmp.Or(strings.Compare(n.key, o.key), strings.Compare(n.name, o.name))
}

func (n sortName) before(o sortName) bool { return n.compare(o) < 0 }

// firstNames is the first names found so far, kept as a heap whose top,
// [0], is the last of them (container/heap).
type firstNames []sortName

func (h firstNames) Len() int           { return len(h) }
func (h firstNames) Less(i, j int) bool { return h[j].before(h[i]) }
func (h firstNames) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *firstNames) Push(x any)        { *h = append(*h, x.(sortName)) }
func (h *firstNames) Pop() any {
	old := *h
	last := old[len(old)-1]
	*h = old[:len(old)-1]
	return last
}

// folderStanding is whether a folder can be a share's, and whether a
// picker may go into it.
type folderStanding struct {
	problem  pb.ShareFolderProblem // why it can't be a share's; UNSPECIFIED if it can
	readOnly bool                  // it can be a read-only share's alone: the homestead account can't write in it
	canOpen  bool
}

// standing returns the standing of the folder name, in f, ".", for f
// itself, given refusal, the rule's refusal of it, or the error of checking
// it. A folder that only holds a directory of Homestead's may be gone into,
// to reach one beside that directory; one that is or lies inside one, or
// /dev, may not.
func standing(f *hostfolder.Folder, name string, refusal error) (folderStanding, error) {
	readable, err := may(f, name, unix.R_OK|unix.X_OK)
	if err != nil {
		return folderStanding{}, err
	}
	own, isOwn := errors.AsType[*hostfolder.OwnFolderError](refusal)
	switch {
	case errors.Is(refusal, hostfolder.ErrDevices):
		return folderStanding{problem: pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_DEVICES}, nil
	case isOwn:
		return folderStanding{problem: pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_HOMESTEAD, canOpen: own.Holds && readable}, nil
	case errors.Is(refusal, fs.ErrPermission):
		return folderStanding{problem: pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_READ}, nil
	case refusal != nil:
		return folderStanding{}, refusal
	case !readable:
		return folderStanding{problem: pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_READ}, nil
	}
	writable, err := may(f, name, unix.W_OK|unix.X_OK)
	if err != nil {
		return folderStanding{}, err
	}
	return folderStanding{readOnly: !writable, canOpen: true}, nil
}

// may reports whether the homestead account may use name, in f, as mode
// asks, by its permissions (faccessat).
func may(f *hostfolder.Folder, name string, mode uint32) (bool, error) {
	switch err := unix.Faccessat(int(f.Fd()), name, mode, 0); {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM), errors.Is(err, unix.EROFS):
		return false, nil
	default:
		return false, &fs.PathError{Op: "access", Path: filepath.Join(f.Name(), name), Err: err}
	}
}

// problemOf returns the problem on the wire of the way a folder can't be a
// share's that err wraps; UNSPECIFIED if it wraps none.
func problemOf(err error) pb.ShareFolderProblem {
	for _, p := range folderProblems {
		if errors.Is(err, p.err) {
			return p.problem
		}
	}
	return pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_UNSPECIFIED
}

// BrowseFolder lists the folders in dir, a folder on this node, called
// node, for a share's folder picker, as SharesService.Browse answers,
// until ctx ends: ownDirs are the directories where this node keeps its
// own files, and log is told of a folder in dir that can't be judged. A
// failure is in a few words for the page, wrapping its cause.
func BrowseFolder(ctx context.Context, node, dir string, ownDirs []string, log *slog.Logger) (*pb.SharesServiceBrowseResponse, error) {
	resp, err := browseFolder(ctx, dir, ownDirs, log)
	switch {
	case err != nil && ctx.Err() != nil:
		return nil, &shareProblem{words: node + " didn't answer", cause: err}
	case err != nil:
		return nil, &shareProblem{words: node + " can't list the folder", cause: err}
	}
	return browsed(node, resp)
}

// BrowseRemoteFolder has node id, called node, at addr, host:port, list the
// folders in dir, a folder there, over h, a NodeH3Client, within ctx, as
// SharesService.Browse answers. A failure is in a few words for the page,
// wrapping its cause, as CheckRemoteFolder's.
func BrowseRemoteFolder(ctx context.Context, h *http.Client, id uuid.UUID, node, addr, dir string) (*pb.SharesServiceBrowseResponse, error) {
	resp, err := NewShareClient(h, "https://"+addr).Browse(transport.WithPeer(ctx, id), &pb.ShareServiceBrowseRequest{Path: dir})
	if err != nil {
		return nil, askProblem(ctx, node, err, "to list folders", "can't list the folder")
	}
	return browsed(node, resp)
}

// browsed is resp, node's answer, by name, in words for the page.
func browsed(node string, resp *pb.ShareServiceBrowseResponse) (*pb.SharesServiceBrowseResponse, error) {
	unlisted, err := problemWords(node, resp.GetUnlisted())
	if err != nil {
		return nil, err
	}
	problem, err := problemWords(node, resp.GetProblem())
	if err != nil {
		return nil, err
	}
	out := &pb.SharesServiceBrowseResponse{Unlisted: unlisted, Problem: problem, ReadOnly: resp.GetReadOnly(), More: resp.GetMore()}
	for _, f := range resp.GetFolders() {
		problem, err := problemWords(node, f.GetProblem())
		if err != nil {
			return nil, err
		}
		out.Folders = append(out.Folders, &pb.BrowsedFolder{Name: f.GetName(), Problem: problem, ReadOnly: f.GetReadOnly(), CanOpen: f.GetCanOpen()})
	}
	return out, nil
}

// problemWords is p, a folder's problem on node, by name, in words for the
// page: "" for UNSPECIFIED. A problem not known is an error.
func problemWords(node string, p pb.ShareFolderProblem) (string, error) {
	if p == pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_UNSPECIFIED {
		return "", nil
	}
	for _, fp := range folderProblems {
		if fp.problem == p {
			return fp.words(node), nil
		}
	}
	return "", &shareProblem{words: node + " can't list the folder", cause: fmt.Errorf("storage: %s answered the folder problem %v", node, p)}
}
