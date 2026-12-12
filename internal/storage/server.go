package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"slices"
	"sync"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/transport"
)

// Server is StorageService: it serves the paired storage this node keeps,
// in its data directory, to the node its gate admits. It must be served
// behind transport.RequireNode, which names the calling node to Hold and
// Call. Prepare and Erase ask for no calling node: the leader's daemon calls
// them in process when it is the storage node.
type Server struct {
	dir     string
	gate    *Gate
	handles *handleSource
	log     *slog.Logger

	mu sync.Mutex
	// folders are the folders each hold has opened, by path in the
	// container; a hold's entry lasts from its grant until it ends.
	folders map[*hold]map[string]*folder
}

var _ pbconnect.StorageServiceHandler = (*Server)(nil)

// NewServer returns the StorageService of the node whose data directory is
// dataDir, admitting the nodes gate admits, and logging to log.
func NewServer(dataDir string, gate *Gate, log *slog.Logger) *Server {
	return &Server{dir: dataDir, gate: gate, handles: newHandleSource(), log: log, folders: map[*hold]map[string]*folder{}}
}

// Hold grants a hold, and keeps it while the stream lasts. A stream that
// breaks leaves the hold kept for holdGrace, for its node to resume: the hold
// ends, and its files close, as the gate says (watch), not as the call does.
func (s *Server) Hold(ctx context.Context, req *pb.StorageServiceHoldRequest, stream pbconnect.StorageServiceHoldServerStream) error {
	node, err := caller(ctx)
	if err != nil {
		return err
	}
	id, err := parseID("record ID", req.GetRecordId())
	if err != nil {
		return err
	}
	for _, p := range req.GetPaths() {
		if err := checkPath(p); err != nil {
			return err
		}
	}
	g, err := s.await(ctx, id, node, req.GetResume(), req.GetPaths(), stream)
	if err != nil || g.hold == nil {
		return err
	}
	ended := s.watch(g)
	if err := stream.Send(&pb.StorageServiceHoldResponse{Held: true, Resumed: g.resumed}); err != nil {
		s.gate.broke(g)
		return err
	}
	select {
	case <-ctx.Done():
		// The stream broke, or its node let the record go, which it then
		// says with Release.
		s.gate.broke(g)
		return nil
	case why := <-ended:
		return connect.NewError(connect.CodeFailedPrecondition, why.Error())
	}
}

// await claims record id for node until the claim is granted, or resumed if
// resume asks, with every path's folder there, and returns the grant. While
// another node holds the record, it sends waiting_for, again whenever the
// holder changes. It returns no hold if ctx ends first.
func (s *Server) await(ctx context.Context, id, node uuid.UUID, resume bool, paths []string, stream pbconnect.StorageServiceHoldServerStream) (grant, error) {
	var waitingFor uuid.UUID
	for {
		changed := s.gate.changes()
		g, err := s.gate.claim(id, node, resume)
		if err != nil {
			return grant{}, claimError(err)
		}
		if err := s.checkPaths(g.folder, paths); err != nil {
			if g.hold != nil {
				err = errors.Join(err, s.end(g))
			}
			return grant{}, err
		}
		if g.hold != nil {
			if !g.resumed {
				s.mu.Lock()
				s.folders[g.hold] = map[string]*folder{}
				s.mu.Unlock()
			}
			return g, nil
		}
		if g.holder != waitingFor {
			waitingFor = g.holder
			if err := stream.Send(&pb.StorageServiceHoldResponse{WaitingFor: waitingFor.String()}); err != nil {
				return grant{}, err
			}
		}
		select {
		case <-ctx.Done():
			return grant{}, nil
		case <-changed:
		}
	}
}

// claimError gives a refused claim its code.
func claimError(err error) error {
	switch {
	case errors.Is(err, errNotReady):
		return connect.NewError(connect.CodeUnavailable, err.Error())
	case errors.Is(err, errNotAssigned):
		return connect.NewError(connect.CodePermissionDenied, err.Error())
	}
	return connect.NewError(connect.CodeInternal, err.Error())
}

// checkPaths returns nil if the folder of each of paths, in record f, has been
// made and is there.
func (s *Server) checkPaths(f Folder, paths []string) error {
	for _, p := range paths {
		if !slices.Contains(f.Created, p) {
			return connect.Errorf(connect.CodeFailedPrecondition, "storage: the folder for %s isn't made yet", p)
		}
		dir := nodefiles.PairedFolder(s.dir, f.Container, f.ID, p)
		info, err := os.Lstat(dir)
		switch {
		case errors.Is(err, os.ErrNotExist):
			return connect.Errorf(connect.CodeNotFound, "storage: the folder for %s is missing: %s", p, dir)
		case err != nil:
			return connect.NewError(connect.CodeInternal, err.Error())
		case !info.IsDir():
			return connect.Errorf(connect.CodeNotFound, "storage: the folder for %s is missing: %s is a %v", p, dir, info.Mode().Type())
		}
	}
	return nil
}

// watch waits, in a goroutine of its own, until g's hold has ended, or
// another stream has resumed it, and then sends why on the channel it
// returns. Once the hold has ended, it closes the files opened under it
// (end). It outlasts the Hold call, whose stream may break first.
func (s *Server) watch(g grant) <-chan error {
	ended := make(chan error, 1)
	go func() {
		for {
			changed := s.gate.changes()
			why := s.gate.holding(g)
			if why == nil {
				<-changed
				continue
			}
			if !errors.Is(why, errResumed) {
				if err := s.end(g); err != nil {
					s.log.Warn("storage: an ended hold's files didn't all close", "record", g.hold.record, "node", g.hold.node, "err", err)
				}
			}
			ended <- why
			return
		}
	}()
	return ended
}

// end ends g's hold, and closes the folders opened under it, and every file
// open in them, unless another stream has resumed it.
func (s *Server) end(g grant) error {
	if !s.gate.release(g) {
		return nil
	}
	s.mu.Lock()
	folders := s.folders[g.hold]
	delete(s.folders, g.hold)
	s.mu.Unlock()
	var errs []error
	for _, f := range folders {
		errs = append(errs, f.close())
	}
	return errors.Join(errs...)
}

func (s *Server) Release(ctx context.Context, req *pb.StorageServiceReleaseRequest) (*pb.StorageServiceReleaseResponse, error) {
	node, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	id, err := parseID("record ID", req.GetRecordId())
	if err != nil {
		return nil, err
	}
	s.gate.letGo(id, node)
	return &pb.StorageServiceReleaseResponse{}, nil
}

func (s *Server) Call(ctx context.Context, req *pb.StorageServiceCallRequest) (*pb.StorageServiceCallResponse, error) {
	node, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	id, err := parseID("record ID", req.GetRecordId())
	if err != nil {
		return nil, err
	}
	g, ok := s.gate.callable(id, node)
	if !ok {
		return nil, connect.Errorf(connect.CodePermissionDenied, "storage: node %s doesn't hold paired storage %s", node, id)
	}
	f, err := s.folder(g, req.GetFolder())
	if err != nil {
		return nil, err
	}
	return f.call(req), nil
}

// folder returns the folder of path, in the record g holds, which it opens at
// its first call.
func (s *Server) folder(g grant, path string) (*folder, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	open, ok := s.folders[g.hold]
	if !ok {
		return nil, connect.NewError(connect.CodePermissionDenied, "storage: the hold has ended")
	}
	if f := open[path]; f != nil {
		return f, nil
	}
	if !slices.Contains(g.folder.Created, path) {
		return nil, connect.Errorf(connect.CodeFailedPrecondition, "storage: the folder for %s isn't made yet", path)
	}
	f, err := openFolder(nodefiles.PairedFolder(s.dir, g.folder.Container, g.folder.ID, path), s.handles)
	if errors.Is(err, os.ErrNotExist) {
		return nil, connect.Errorf(connect.CodeNotFound, "storage: the folder for %s is missing", path)
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error())
	}
	open[path] = f
	return f, nil
}

func (s *Server) Prepare(_ context.Context, req *pb.StorageServicePrepareRequest) (*pb.StorageServicePrepareResponse, error) {
	id, err := parseID("record ID", req.GetRecordId())
	if err != nil {
		return nil, err
	}
	if err := quadlet.CheckName(req.GetContainer()); err != nil {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "storage: %v", err)
	}
	for _, p := range slices.Concat(req.GetPaths(), req.GetCreated()) {
		if err := checkPath(p); err != nil {
			return nil, err
		}
	}
	created := slices.Clone(req.GetCreated())
	for _, p := range req.GetPaths() {
		if slices.Contains(created, p) {
			continue
		}
		if err := os.MkdirAll(nodefiles.PairedFolder(s.dir, req.GetContainer(), id, p), 0o700); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err.Error())
		}
		created = append(created, p)
	}
	return &pb.StorageServicePrepareResponse{Created: created}, nil
}

// Erase deletes the folders of a record marked for deletion that no node
// holds, waiting for the mark if it hasn't reached this node yet
// (Gate.awaitErasable).
func (s *Server) Erase(ctx context.Context, req *pb.StorageServiceEraseRequest) (*pb.StorageServiceEraseResponse, error) {
	id, err := parseID("record ID", req.GetRecordId())
	if err != nil {
		return nil, err
	}
	f, err := s.gate.awaitErasable(ctx, id)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	if err := os.RemoveAll(nodefiles.PairedRecordDir(s.dir, f.Container, id)); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error())
	}
	return &pb.StorageServiceEraseResponse{}, nil
}

// caller returns the node that made the call whose context ctx is. A call
// with no calling node is a programming error: the service is not behind
// transport.RequireNode.
func caller(ctx context.Context) (uuid.UUID, error) {
	id, ok := transport.NodeFromContext(ctx)
	if !ok {
		return uuid.Nil, connect.NewError(connect.CodeInternal, "storage: the call names no calling node: StorageService must be served behind transport.RequireNode")
	}
	return id, nil
}

// parseID parses text, the ID of what, which must be a UUID's canonical text,
// and not the nil UUID.
func parseID(what, text string) (uuid.UUID, error) {
	id, err := uuid.Parse(text)
	if err != nil || id.String() != text || id == uuid.Nil {
		return uuid.Nil, connect.Errorf(connect.CodeInvalidArgument, "storage: %s %q isn't a canonical UUID other than the nil one", what, text)
	}
	return id, nil
}

// checkPath returns nil if p is a path in a container that paired storage may
// keep: absolute, clean, and not /.
func checkPath(p string) error {
	if !path.IsAbs(p) || path.Clean(p) != p || p == "/" {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("storage: %q isn't an absolute, clean path other than /", p))
	}
	return nil
}
