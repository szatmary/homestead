package storage

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/hostfolder"
	"github.com/szatmary/homestead/internal/transport"
)

// A share's folder picker lists the folders in a folder on the share's
// node (browseFolder), each with whether it can be a share's folder, by
// the rule a share's folder is checked by (hostfolder), and whether the
// picker may go into it. Whether the homestead account may read and write
// a folder is told by its permissions (access), not by making a file, as
// the check as a share is saved does: a picker lists a thousand folders,
// and leaves them as they were.

// maxBrowsed is the most folders a folder picker is shown of one folder.
const maxBrowsed = 1000

// browseFolder lists the folders in dir, a folder on this node, absolute
// and clean, as ShareService.Browse states: ownDirs are the directories
// where this node keeps its own files.
func browseFolder(dir string, ownDirs []string) (*pb.ShareServiceBrowseResponse, error) {
	d, refusal, err := hostfolder.Open(dir, ownDirs)
	if err != nil {
		err = openError(dir, err)
		if p := problemOf(err); p != pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_UNSPECIFIED {
			return &pb.ShareServiceBrowseResponse{Unlisted: p}, nil
		}
		return nil, err
	}
	resp, err := listFolders(d, dir, refusal, ownDirs)
	return resp, errors.Join(err, d.Close())
}

// listFolders lists the folders in d, the folder at dir, which the rule
// refuses as refusal, or not, if refusal is nil.
func listFolders(d *os.File, dir string, refusal error, ownDirs []string) (*pb.ShareServiceBrowseResponse, error) {
	problem, canOpen, err := standing(dir, refusal)
	if err != nil {
		return nil, err
	}
	if !canOpen {
		return &pb.ShareServiceBrowseResponse{Unlisted: problem}, nil
	}
	names, err := folderNames(d, dir)
	if err != nil {
		return nil, err
	}
	resp := &pb.ShareServiceBrowseResponse{Problem: problem, More: len(names) > maxBrowsed}
	for _, name := range names[:min(len(names), maxBrowsed)] {
		path := filepath.Join(dir, name)
		problem, canOpen, err := standing(path, hostfolder.Check(path, ownDirs))
		switch {
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, hostfolder.ErrChanged):
			continue // gone, or changed, since it was listed
		case err != nil:
			return nil, err
		}
		resp.Folders = append(resp.Folders, &pb.ShareBrowseFolder{Name: name, Problem: problem, CanOpen: canOpen})
	}
	return resp, nil
}

// folderNames returns the names of the folders in d, the folder at dir,
// and of the symbolic links in it that lead to a folder, sorted by name,
// in any case. A link that leads nowhere this node can reach is no folder.
// A name that isn't UTF-8 is left out: no answer can carry it, and no
// share's folder can name it.
func folderNames(d *os.File, dir string) ([]string, error) {
	entries, err := d.ReadDir(-1)
	if err != nil {
		return nil, fmt.Errorf("storage: list %s: %w", dir, err)
	}
	var names []string
	for _, e := range entries {
		if !utf8.ValidString(e.Name()) {
			continue
		}
		if e.Type()&fs.ModeSymlink != 0 {
			info, err := os.Stat(filepath.Join(dir, e.Name()))
			switch {
			case errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.ELOOP), errors.Is(err, syscall.ENOTDIR):
				continue
			case err != nil:
				return nil, err
			}
			if info.IsDir() {
				names = append(names, e.Name())
			}
			continue
		}
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(strings.Compare(strings.ToLower(a), strings.ToLower(b)), strings.Compare(a, b))
	})
	return names, nil
}

// standing returns why the folder at path can't be a share's, if it can't,
// and whether a picker may go into it, given refusal, the rule's refusal of
// it (hostfolder.Check), or the error of checking it. A folder that only
// holds a directory of Homestead's may be gone into, to reach one beside
// that directory; one that is or lies inside one, or /dev, may not.
func standing(path string, refusal error) (pb.ShareFolderProblem, bool, error) {
	readable, err := may(path, unix.R_OK|unix.X_OK)
	if err != nil {
		return 0, false, err
	}
	own, isOwn := errors.AsType[*hostfolder.OwnFolderError](refusal)
	switch {
	case errors.Is(refusal, hostfolder.ErrDevices):
		return pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_DEVICES, false, nil
	case isOwn:
		return pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_HOMESTEAD, own.Holds && readable, nil
	case errors.Is(refusal, fs.ErrPermission):
		return pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_READ, false, nil
	case refusal != nil:
		return 0, false, refusal
	case !readable:
		return pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_READ, false, nil
	}
	writable, err := may(path, unix.W_OK|unix.X_OK)
	if err != nil {
		return 0, false, err
	}
	if !writable {
		return pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_WRITE, true, nil
	}
	return pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_UNSPECIFIED, true, nil
}

// may reports whether the homestead account may use the file at path, as
// mode asks, by its permissions (access).
func may(path string, mode uint32) (bool, error) {
	switch err := unix.Access(path, mode); {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM), errors.Is(err, unix.EROFS):
		return false, nil
	default:
		return false, &fs.PathError{Op: "access", Path: path, Err: err}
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
// node, for a share's folder picker, as SharesService.Browse answers:
// ownDirs are the directories where this node keeps its own files. A
// failure is in a few words for the page, wrapping its cause.
func BrowseFolder(node, dir string, ownDirs []string) (*pb.SharesServiceBrowseResponse, error) {
	resp, err := browseFolder(dir, ownDirs)
	if err != nil {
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
	out := &pb.SharesServiceBrowseResponse{Unlisted: unlisted, Problem: problem, More: resp.GetMore()}
	for _, f := range resp.GetFolders() {
		problem, err := problemWords(node, f.GetProblem())
		if err != nil {
			return nil, err
		}
		out.Folders = append(out.Folders, &pb.BrowsedFolder{Name: f.GetName(), Problem: problem, CanOpen: f.GetCanOpen()})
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
