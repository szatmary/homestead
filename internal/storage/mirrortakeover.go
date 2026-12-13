package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/transport"
)

// A new owner's start: as a Synced folder's container starts on a node of
// its list other than the one that owned the folder at the generation
// before, the new owner's copy first takes what the previous owner's copy
// has that it lacks (takeOver): the calls of the previous owner's log after
// the copy's position (MirrorService.Log), or, where that log can't give
// them, all that differs, by comparison (catchUp). The previous owner's
// copy is read once its storage-client has let go of it: the new owner
// waits while it hasn't, as while the container stops there and its senders
// drain. A previous owner that can't be reached is passed over: the copy
// starts as it is, and what that node wrote past the copy's position is
// lost (the spec's split brain).

// errPreviousInUse is the error of takeOver while the previous owner's copy
// is still in use there: the mount waits.
var errPreviousInUse = errors.New("storage: the previous owner's copy is still in use there")

// errNotApplied is the error of takeLog for a call of the previous owner's
// log that its copy can't take, as one through a file the previous owner
// opened before the copy's position: the copy is compared instead.
var errNotApplied = errors.New("storage: the copy can't take the previous owner's call")

// takeOver brings this node's copy of the Synced folder key, which files
// serves, and whose position place holds as pos, up to the copy of
// previous, the node of the list that owned it at the generation before,
// through h, until ctx ends (see above). It returns the copy's position
// then.
func takeOver(ctx context.Context, h *http.Client, files *folder, place *positionFile, pos copyPosition, key mirrorKey, previous *pb.StorageMirror, logger *slog.Logger) (copyPosition, error) {
	node := uuid.MustParse(previous.GetNodeId())
	if previous.GetAddress() == "" {
		startsAlone(logger, node, pos, errors.New("no address is known for it"))
		return pos, nil
	}
	from := newMirrorClient(h, "https://"+previous.GetAddress())
	ctx = transport.WithPeer(ctx, node)
	if pos.held() && pos.state == copyClean {
		next, err := takeLog(ctx, from, files, place, pos, key)
		if err == nil {
			return next, nil
		}
		if code, answered := answer(err); !errors.Is(err, errNotApplied) && (!answered || code != connect.CodeFailedPrecondition) {
			return next, previousFailed(logger, node, next, err)
		}
		logger.Info("storage: a Synced folder's copy compares itself with its previous owner's, whose log can't bring it up to date", "node", node, "why", err)
		pos = next
	}
	next, err := compareWith(ctx, from, files, place, pos, key)
	if err != nil {
		return next, previousFailed(logger, node, next, err)
	}
	return next, nil
}

// previousFailed returns what err, of a call to node, the previous owner,
// means for the start of the copy at pos: nil if node couldn't be reached,
// as the copy then starts as it is; errPreviousInUse while node's copy is
// in use there; err otherwise.
func previousFailed(logger *slog.Logger, node uuid.UUID, pos copyPosition, err error) error {
	switch code, answered := answer(err); {
	case !answered:
		startsAlone(logger, node, pos, err)
		return nil
	case code == connect.CodeUnavailable:
		return fmt.Errorf("%w: node %s: %w", errPreviousInUse, node, err)
	}
	return fmt.Errorf("storage: take the copy of node %s, the previous owner: %w", node, err)
}

// answer returns the code of err, of a call to another node, if that node
// answered with it, and reports whether it did: an error of the transport,
// or of this node, is none.
func answer(err error) (connect.Code, bool) {
	cerr, ok := errors.AsType[*connect.Error](err)
	if !ok || !cerr.IsRemote() {
		return 0, false
	}
	return cerr.Code(), true
}

// startsAlone logs that the copy at pos starts as it is, as node, its
// previous owner, can't be reached, as err says.
func startsAlone(logger *slog.Logger, node uuid.UUID, pos copyPosition, err error) {
	logger.Warn("storage: a Synced folder starts on this node's copy: its previous owner can't be reached, and what it wrote past the copy's position is lost",
		"node", node, "applied", pos.seq, "differs", pos.state == copyDiffers, "err", err)
}

// takeLog applies to the copy that files serves, at pos, the calls of
// from's log after pos (Log), and returns the copy's position then, saved
// clean once it took any. A call the copy can't take is errNotApplied.
func takeLog(ctx context.Context, from pbconnect.MirrorServiceClient, files *folder, place *positionFile, pos copyPosition, key mirrorKey) (copyPosition, error) {
	stream, err := from.Log(ctx, &pb.MirrorServiceLogRequest{Container: key.container, Folder: key.folder, After: heldOf(pos)})
	if err != nil {
		return pos, err
	}
	defer func() { _ = stream.Close() }()
	apply := newCopyApplier(files)
	next := pos
	for {
		resp, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return next, errors.Join(err, apply.releaseAll())
		}
		for _, op := range resp.GetOps() {
			if op.GetSeq() != next.seq+1 || op.GetGeneration() != pos.generation || !changingCall(op.GetCall()) {
				return next, errors.Join(fmt.Errorf("%w: call %d, %v, of generation %d, after call %d of generation %d",
					errNotApplied, op.GetSeq(), op.GetCall().GetOp(), op.GetGeneration(), next.seq, pos.generation), apply.releaseAll())
			}
			if next.state == copyClean {
				next.state = copyDirty
				if err := place.save(next); err != nil {
					return next, errors.Join(err, apply.releaseAll())
				}
			}
			if err := apply.run(op.GetCall()); err != nil {
				return next, errors.Join(fmt.Errorf("%w: call %d, %v: %w", errNotApplied, op.GetSeq(), op.GetCall().GetOp(), err), apply.releaseAll())
			}
			next.seq = op.GetSeq()
		}
	}
	if err := apply.releaseAll(); err != nil {
		return next, err
	}
	if next.state == copyClean {
		return next, nil
	}
	if err := syncFolder(files); err != nil {
		return next, err
	}
	next.state = copyClean
	return next, place.save(next)
}

// compareWith makes the copy that files serves, at pos, the same as
// from's (catchUp), and returns the position from's held then, saved
// clean. The copy differs until then.
func compareWith(ctx context.Context, from pbconnect.MirrorServiceClient, files *folder, place *positionFile, pos copyPosition, key mirrorKey) (copyPosition, error) {
	if pos.state != copyDiffers {
		pos.state = copyDiffers
		if err := place.save(pos); err != nil {
			return pos, err
		}
	}
	held, _, err := catchUp(ctx, from, key, files.root)
	if err != nil {
		return pos, err
	}
	next, err := positionOf(held)
	if err != nil {
		return pos, err
	}
	if err := syncFolder(files); err != nil {
		return pos, err
	}
	return next, place.save(next)
}

// Log streams the calls of this node's log of a Synced folder, as
// peer.proto states. The copy's position file is held, shared, as the log
// is read: the storage-client doesn't open the copy meanwhile.
func (s *MirrorServer) Log(ctx context.Context, req *pb.MirrorServiceLogRequest, stream pbconnect.MirrorServiceLogServerStream) error {
	key, _, err := s.reader(ctx, req.GetContainer(), req.GetFolder())
	if err != nil {
		return err
	}
	after, err := positionOf(req.GetAfter())
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	refuse := func(format string, args ...any) error {
		return connect.Errorf(connect.CodeFailedPrecondition, "storage: this node's copy of %s in %s "+format, append([]any{key.folder, key.container}, args...)...)
	}
	dir := nodefiles.SyncedLog(s.cfg.Dir, key.container, key.folder)
	err = withPosition(dir, func(pos copyPosition) error {
		switch {
		case pos.owner != s.cfg.Self:
			return refuse("holds no log of its own")
		case pos.state != copyClean:
			return refuse("wasn't saved clean at its log's last call")
		case pos.generation != after.generation || pos.log != after.log || pos.logNumber != after.logNumber || pos.owner != after.owner:
			return refuse("holds log %s, number %d, of generation %d, not node %s's log %s, number %d, of generation %d",
				pos.log, pos.logNumber, pos.generation, after.owner, after.log, after.logNumber, after.generation)
		case pos.seq < after.seq:
			return refuse("holds calls up to %d, before %d", pos.seq, after.seq)
		}
		l, err := openMirrorLog(dir)
		if err != nil {
			return refuse("has no log whole: %v", err)
		}
		defer func() { _ = l.close() }()
		if l.id != pos.log || l.number != pos.logNumber || l.last() != pos.seq {
			return refuse("has log %s, number %d, up to call %d, and was saved at log %s, number %d, call %d", l.id, l.number, l.last(), pos.log, pos.logNumber, pos.seq)
		}
		for next := after.seq + 1; next <= pos.seq; {
			ops, err := l.from(next)
			if errors.Is(err, errTrimmed) {
				return refuse("no longer keeps call %d of its log", next)
			}
			if err != nil {
				return err
			}
			if err := stream.Send(&pb.MirrorServiceLogResponse{Ops: ops}); err != nil {
				return err
			}
			next = ops[len(ops)-1].GetSeq() + 1
		}
		return nil
	})
	if errors.Is(err, errCopyInUse) {
		return connect.Errorf(connect.CodeUnavailable, "storage: this node's copy of %s in %s is still in use on this node", key.folder, key.container)
	}
	return err
}
