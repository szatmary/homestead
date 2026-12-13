package storage

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"syscall"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/hostfolder"
	"github.com/szatmary/homestead/internal/transport"
)

// A share's folder is checked on its node as the share is saved
// (checkFolder), and again whenever it is opened (openShareFolder): by the
// ShareServer, for another node's session, and by the storage-client, for
// the containers on the share's own node. Each time the folder is opened
// once, through its symbolic links, as it is checked (hostfolder.OpenDir):
// it may not be, hold, or lie inside a directory where Homestead keeps its
// own files, nor be /dev or lie inside it, which no container may be
// given. A session serves the very directory checked, so no link swapped in
// meanwhile changes which folder it serves. A read-only share's folder is
// opened read only (folder.readOnly), for a session and for the containers
// on its own node alike: it refuses every change, whatever the caller asks.

// The ways a folder can't be a share's.
var (
	errNoFolder   = errors.New("storage: nothing is at the folder's path")
	errNotAFolder = errors.New("storage: the folder's path leads to no folder")
	errCantRead   = errors.New("storage: the homestead account can't open the folder")
	errCantWrite  = errors.New("storage: the homestead account can't make and remove a file in the folder, as a share that isn't read only needs")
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

// openShareRoot opens dir, a share's folder on this node, through its
// symbolic links, unless it can't be a share's: it isn't there, or isn't a
// folder, or can't be opened, or it is one no container may be given, by
// ownDirs, the directories where this node keeps its own files
// (hostfolder.OpenDir). The root returned is of the very directory
// checked, not of the one dir leads to now. Otherwise its error wraps the
// way the folder can't be a share's, if it is one of them.
func openShareRoot(dir string, ownDirs []string) (*os.Root, error) {
	d, err := hostfolder.OpenDir(dir, ownDirs)
	switch {
	case errors.Is(err, hostfolder.ErrDevices):
		return nil, fmt.Errorf("%w: %s: %w", errDevices, dir, err)
	case errors.As(err, new(*hostfolder.OwnFolderError)):
		return nil, fmt.Errorf("%w: %s: %w", errHomestead, dir, err)
	case err != nil:
		return nil, openError(dir, err)
	}
	root, err := os.OpenRoot(openFilePath(d))
	if err != nil {
		err = fmt.Errorf("storage: open the folder checked, %s: %w", dir, err)
	}
	if closeErr := d.Close(); closeErr != nil {
		err = errors.Join(err, closeErr)
		if root != nil {
			err, root = errors.Join(err, root.Close()), nil
		}
	}
	return root, err
}

// openError is the way a folder can't be a share's that err, the error of
// opening dir, gives, wrapping err; err itself if it gives none. A path
// that leads to something other than a folder is not a folder; one that
// passes through something other than a folder leads to none.
func openError(dir string, err error) error {
	if errors.Is(err, syscall.ENOTDIR) {
		if info, statErr := os.Stat(dir); statErr == nil && !info.IsDir() {
			return fmt.Errorf("%w: %s is a %v: %w", errNotAFolder, dir, info.Mode().Type(), err)
		}
	}
	return reachError(err)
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
// folder, read only or not: it opens, through its symbolic links, as a
// folder that no rule refuses (openShareRoot), which the homestead account
// can list, and, unless the share is read only, make and remove a file in.
// Otherwise its error wraps the way the folder can't be a share's, if it is
// one of them.
func checkFolder(dir string, ownDirs []string, readOnly bool) error {
	root, err := openShareRoot(dir, ownDirs)
	if err != nil {
		return err
	}
	err = checkList(root)
	if err == nil && !readOnly {
		err = checkWrite(root)
	}
	return errors.Join(err, root.Close())
}

// checkList returns nil if the homestead account can list the folder of
// root.
func checkList(root *os.Root) error {
	d, err := root.Open(".")
	if err != nil {
		return reachError(err)
	}
	_, err = d.ReadDir(1)
	if err := errors.Join(ignoreEOF(err), d.Close()); err != nil {
		return reachError(err)
	}
	return nil
}

// checkWrite returns nil if the homestead account can make and remove a
// file in the folder of root.
func checkWrite(root *os.Root) error {
	name := ".homestead-check-" + rand.Text()
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("%w: %w", errCantWrite, err)
	}
	if err := errors.Join(f.Close(), root.Remove(name)); err != nil {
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

// openShareFolder opens dir, a share's folder on this node, to serve, read
// only or not, once it passes openShareRoot: the folder served is the
// directory checked.
func openShareFolder(dir string, ownDirs []string, handles *handleSource, readOnly bool) (*folder, error) {
	root, err := openShareRoot(dir, ownDirs)
	if err != nil {
		return nil, err
	}
	return newFolder(root, handles, readOnly)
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

// CheckFolder checks that dir, a folder on this node, can be a share's,
// read only or not, and returns why not in a few words for the page, which
// may name node, this node, by name, wrapping the cause; nil if it can.
// ownDirs are the directories where this node keeps its own files.
func CheckFolder(node, dir string, ownDirs []string, readOnly bool) error {
	if err := checkFolder(dir, ownDirs, readOnly); err != nil {
		return folderProblem(node, err, "can't check the folder")
	}
	return nil
}

// CheckRemoteFolder has node id, called node, at addr, host:port, check that
// dir, a folder there, can be a share's, read only or not, over h, a
// NodeH3Client, within ctx, and returns why not in a few words for the
// page, wrapping the cause; nil if it can. A node that doesn't answer
// before ctx's deadline, as one whose disk spins up, didn't answer; one
// that is away fails its QUIC handshake sooner, and is offline (unreached).
func CheckRemoteFolder(ctx context.Context, h *http.Client, id uuid.UUID, node, addr, dir string, readOnly bool) error {
	_, err := NewShareClient(h, "https://"+addr).Check(transport.WithPeer(ctx, id), &pb.ShareServiceCheckRequest{Path: dir, ReadOnly: readOnly})
	if err == nil {
		return nil
	}
	if refused := refusedFolder(err); refused != nil {
		return folderProblem(node, refused, "can't check the folder")
	}
	return askProblem(ctx, node, err, "the check", "can't check the folder")
}

// askProblem is why a call that asked node, by name, about a folder there
// within ctx, and failed with err, with no verdict on the folder, failed,
// in a few words, wrapping err: the node didn't answer before ctx's
// deadline; can't be reached (unreached); refused the call, called what;
// or else cant, which says what it can't do.
func askProblem(ctx context.Context, node string, err error, what, cant string) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &shareProblem{words: node + " didn't answer", cause: err}
	}
	if !nodeRefused(err) {
		return unreached(node, err)
	}
	if connect.CodeOf(err) == connect.CodePermissionDenied {
		return &shareProblem{words: node + " refused " + what, cause: err}
	}
	return &shareProblem{words: node + " " + cant, cause: err}
}
