package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"syscall"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/transport"
)

// A share's folder is checked on its node as the share is saved
// (checkFolder), and again whenever it is opened (openShareFolder): by the
// ShareServer, for another node's session, and by the storage-client, for
// the containers on the share's own node. Each time its symbolic links are
// resolved first, as one may have changed since: the folder it leads to may
// not reach a directory where Homestead keeps its own files, nor /dev
// (quadlet.CheckHostFolder), which no container may be given.

// The ways a folder can't be a share's.
var (
	errNoFolder   = errors.New("storage: nothing is at the folder's path")
	errNotAFolder = errors.New("storage: the folder's path leads to no folder")
	errCantRead   = errors.New("storage: the homestead account can't open the folder")
	errCantWrite  = errors.New("storage: the homestead account can't make and remove a file in the folder")
	errHomestead  = errors.New("storage: the folder reaches a directory where Homestead keeps its own files")
	errDevices    = errors.New("storage: the folder is /dev, or lies inside it")
)

// folderProblems ties each way a folder can't be a share's to its problem
// on the wire, and to its words for the page, which may name the folder's
// node.
var folderProblems = []struct {
	err     error
	problem pb.ShareFolderProblem
	words   func(node string) string
}{
	{errNoFolder, pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_MISSING, func(node string) string { return "no such folder on " + node }},
	{errNotAFolder, pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_NOT_A_FOLDER, func(string) string { return "not a folder" }},
	{errCantRead, pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_READ, func(string) string { return "Homestead can't read there" }},
	{errCantWrite, pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_WRITE, func(string) string { return "Homestead can't write there" }},
	{errHomestead, pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_HOMESTEAD, func(string) string { return "Homestead's own folder" }},
	{errDevices, pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_DEVICES, func(string) string { return "a device folder" }},
}

// resolveShareFolder returns dir, a share's folder on this node, with its
// symbolic links resolved, unless it can't be a share's: it isn't there, or
// can't be reached, or it reaches one of ownDirs, the directories where
// this node keeps its own files, or /dev.
func resolveShareFolder(dir string, ownDirs []string) (string, error) {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", reachError(err)
	}
	own, err := resolveAll(ownDirs)
	if err != nil {
		return "", err
	}
	switch err := quadlet.CheckHostFolder(resolved, own); {
	case errors.Is(err, quadlet.ErrDeviceFolder):
		return "", fmt.Errorf("%w: %s leads to %s", errDevices, dir, resolved)
	case err != nil:
		return "", fmt.Errorf("%w: %s leads to %s: %w", errHomestead, dir, resolved, err)
	}
	return resolved, nil
}

// resolveAll returns dirs with their symbolic links resolved. A directory
// that isn't there is kept as it is: no folder lies inside it, and none
// holds it but those that hold its path.
func resolveAll(dirs []string) ([]string, error) {
	out := make([]string, len(dirs))
	for i, dir := range dirs {
		resolved, err := filepath.EvalSymlinks(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			resolved = filepath.Clean(dir)
		case err != nil:
			return nil, fmt.Errorf("storage: resolve %s: %w", dir, err)
		}
		out[i] = resolved
	}
	return out, nil
}

// reachError is the way a folder can't be a share's that err, an error of
// reaching its path, gives, wrapping err; err itself if it gives none.
func reachError(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return fmt.Errorf("%w: %w", errNoFolder, err)
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("%w: %w", errCantRead, err)
	}
	return err
}

// checkFolder returns nil if dir, a path on this node, can be a share's
// folder: it leads, through its symbolic links, to a folder that reaches
// none of ownDirs, nor /dev (resolveShareFolder), which the homestead
// account can list, and make and remove a file in. Otherwise its error
// wraps the way the folder can't be a share's, if it is one of them.
func checkFolder(dir string, ownDirs []string) error {
	resolved, err := resolveShareFolder(dir, ownDirs)
	if err != nil {
		return err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return reachError(err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s is a %v", errNotAFolder, resolved, info.Mode().Type())
	}
	d, err := os.Open(resolved)
	if err != nil {
		return reachError(err)
	}
	_, err = d.ReadDir(1)
	if err := errors.Join(ignoreEOF(err), d.Close()); err != nil {
		return reachError(err)
	}
	f, err := os.CreateTemp(resolved, ".homestead-check-")
	if err != nil {
		return fmt.Errorf("%w: %w", errCantWrite, err)
	}
	if err := errors.Join(f.Close(), os.Remove(f.Name())); err != nil {
		return fmt.Errorf("%w: %w", errCantWrite, err)
	}
	return nil
}

func ignoreEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// openShareFolder opens dir, a share's folder on this node, to serve, once
// it passes resolveShareFolder: the folder opened is the one it resolved.
func openShareFolder(dir string, ownDirs []string, handles *handleSource) (*folder, error) {
	resolved, err := resolveShareFolder(dir, ownDirs)
	if err != nil {
		return nil, err
	}
	f, err := openFolder(resolved, handles)
	switch {
	case errors.Is(err, syscall.ENOTDIR):
		return nil, fmt.Errorf("%w: %s: %w", errNotAFolder, resolved, err)
	case err != nil:
		return nil, reachError(err)
	}
	return f, nil
}

// folderProblem is err, an error of a share's folder on node, by name, in a
// few words for the page: the words of the way the folder can't be a
// share's, if err wraps one, and otherwise, what node can't do.
func folderProblem(node string, err error, otherwise string) error {
	for _, p := range folderProblems {
		if errors.Is(err, p.err) {
			return &shareProblem{words: p.words(node), cause: err}
		}
	}
	return &shareProblem{words: node + " " + otherwise, cause: err}
}

// folderRefusal is ShareService's refusal of a share's folder, which failed
// with err: FailedPrecondition, with the folder's ShareFolderRefusal, if err
// wraps a way the folder can't be a share's, and Internal otherwise.
func folderRefusal(err error) *connect.Error {
	for _, p := range folderProblems {
		if !errors.Is(err, p.err) {
			continue
		}
		detail, detailErr := connectproto.NewErrorDetail(&pb.ShareFolderRefusal{Problem: p.problem})
		if detailErr != nil {
			return connect.NewError(connect.CodeInternal, err.Error()).WithCause(errors.Join(err, detailErr))
		}
		return connect.NewError(connect.CodeFailedPrecondition, err.Error()).WithCause(err).WithDetail(detail)
	}
	return connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
}

// refusalDetail is the full name of ShareFolderRefusal, the type of its
// error detail.
var refusalDetail = string((&pb.ShareFolderRefusal{}).ProtoReflect().Descriptor().FullName())

// refusedFolder returns the way a folder can't be a share's that err, a
// ShareService call's, gives in its ShareFolderRefusal, wrapping err; nil
// if err gives none. A refusal that names no way known is an error.
func refusedFolder(err error) error {
	e, ok := errors.AsType[*connect.Error](err)
	if !ok || !e.IsRemote() || e.Code() != connect.CodeFailedPrecondition {
		return nil
	}
	for _, d := range e.Details() {
		if d.Type != refusalDetail {
			continue
		}
		var refusal pb.ShareFolderRefusal
		if decodeErr := proto.Unmarshal(d.Value, &refusal); decodeErr != nil {
			return fmt.Errorf("storage: decode the folder's refusal: %w: %w", decodeErr, err)
		}
		for _, p := range folderProblems {
			if p.problem == refusal.GetProblem() {
				return fmt.Errorf("%w: %w", p.err, err)
			}
		}
		return fmt.Errorf("storage: the folder's refusal gives the problem %v: %w", refusal.GetProblem(), err)
	}
	return nil
}

// CheckFolder checks that dir, a folder on this node, can be a share's, and
// returns why not in a few words for the page, which may name node, this
// node, by name, wrapping the cause; nil if it can. ownDirs are the
// directories where this node keeps its own files.
func CheckFolder(node, dir string, ownDirs []string) error {
	if err := checkFolder(dir, ownDirs); err != nil {
		return folderProblem(node, err, "can't check the folder")
	}
	return nil
}

// CheckRemoteFolder has node id, called node, at addr, host:port, check that
// dir, a folder there, can be a share's, over h, a NodeH3Client, within
// ctx, and returns why not in a few words for the page, wrapping the cause;
// nil if it can.
func CheckRemoteFolder(ctx context.Context, h *http.Client, id uuid.UUID, node, addr, dir string) error {
	_, err := NewShareClient(h, "https://"+addr).Check(transport.WithPeer(ctx, id), &pb.ShareServiceCheckRequest{Path: dir})
	if err == nil {
		return nil
	}
	if refused := refusedFolder(err); refused != nil {
		return folderProblem(node, refused, "can't check the folder")
	}
	if !nodeRefused(err) {
		return unreached(node, err)
	}
	if connect.CodeOf(err) == connect.CodePermissionDenied {
		return &shareProblem{words: node + " refused the check", cause: err}
	}
	return &shareProblem{words: node + " can't check the folder", cause: err}
}
