package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"syscall"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// The local socket (spec §5, "Local commands") is how this machine's own
// commands call the daemon: LocalService, as plain HTTP, on a Unix socket in
// the data directory, mode 0600, in a directory others may at most search
// (nodefiles.PrepareDir), so that only the daemon's account and root reach
// it. Reaching it is the credential: no call takes a login.

// socketMode is the local socket's mode: its owner's alone, the daemon's
// account, which root reaches too.
const socketMode = 0o600

// listenLocal listens on the local socket in dir. A socket left there by a
// daemon that stopped without removing it is replaced; one that a daemon
// still serves, or a file that is not a socket, is an error naming it.
func listenLocal(dir string) (net.Listener, error) {
	path := nodefiles.SocketPath(dir)
	// The kernel's limit, with room for the terminating NUL.
	if limit := len(syscall.RawSockaddrUnix{}.Path) - 1; len(path) > limit {
		return nil, fmt.Errorf("daemon: the local socket's path, %s, is %d bytes long, and a Unix socket's may be at most %d: choose a shorter data directory", path, len(path), limit)
	}
	if err := removeStaleSocket(path); err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("daemon: listen on the local socket: %w", err)
	}
	if err := os.Chmod(path, socketMode); err != nil {
		return nil, errors.Join(fmt.Errorf("daemon: the local socket: %w", err), ln.Close())
	}
	return ln, nil
}

// removeStaleSocket removes the socket at path if no daemon serves it: one
// left by a daemon that stopped without removing it. Nothing at path is no
// error.
func removeStaleSocket(path string) error {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("daemon: the local socket: %w", err)
	case info.Mode().Type() != os.ModeSocket:
		return fmt.Errorf("daemon: %s, where the local socket goes, is not a socket: move it away", path)
	}
	conn, err := net.Dial("unix", path)
	switch {
	case err == nil:
		return errors.Join(fmt.Errorf("daemon: another homestead daemon serves %s: stop it first", path), conn.Close())
	case !errors.Is(err, syscall.ECONNREFUSED):
		return fmt.Errorf("daemon: check whether another homestead daemon serves %s: %w", path, err)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("daemon: remove the socket that a stopped daemon left: %w", err)
	}
	return nil
}

// localServer returns the local socket's server, whose calls end when ctx
// does.
func (d *Daemon) localServer(ctx context.Context) *http.Server {
	rpc := connect.NewServer()
	pbconnect.RegisterLocalServiceHandler(rpc, localService{d})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	return &http.Server{
		Handler:     mux,
		BaseContext: func(net.Listener) context.Context { return ctx },
		ErrorLog:    slog.NewLogLogger(d.cfg.Log.Handler(), slog.LevelWarn),
	}
}

// localService is LocalService, as the daemon serves it on its local socket:
// each call is the daemon's, and its error gets its code from localError.
type localService struct{ d *Daemon }

func (l localService) Init(ctx context.Context, _ *pb.LocalServiceInitRequest) (*pb.LocalServiceInitResponse, error) {
	if err := l.d.initialize(ctx); err != nil {
		return nil, localError(err)
	}
	return &pb.LocalServiceInitResponse{}, nil
}

func (l localService) Join(ctx context.Context, req *pb.LocalServiceJoinRequest, stream pbconnect.LocalServiceJoinServerStream) error {
	if err := l.d.join(ctx, req.GetAddress(), stream.Send); err != nil {
		return localError(err)
	}
	return nil
}

func (l localService) Leave(ctx context.Context, req *pb.LocalServiceLeaveRequest) (*pb.LocalServiceLeaveResponse, error) {
	confirmed, forced, err := l.d.leave(ctx, req.GetForce(), req.GetDestroyCluster())
	if err != nil {
		return nil, localError(err)
	}
	return &pb.LocalServiceLeaveResponse{Confirmed: confirmed, Forced: forced}, nil
}

func (l localService) Status(context.Context, *pb.LocalServiceStatusRequest) (*pb.LocalServiceStatusResponse, error) {
	status, err := l.d.status()
	if err != nil {
		return nil, localError(err)
	}
	return status, nil
}

func (l localService) ResetPassword(ctx context.Context, _ *pb.LocalServiceResetPasswordRequest) (*pb.LocalServiceResetPasswordResponse, error) {
	code, err := l.d.resetPassword(ctx)
	if err != nil {
		return nil, localError(err)
	}
	return &pb.LocalServiceResetPasswordResponse{SetupCode: code}, nil
}

func (l localService) Ports(context.Context, *pb.LocalServicePortsRequest) (*pb.LocalServicePortsResponse, error) {
	var ports []uint32
	for _, p := range l.d.ports() {
		ports = append(ports, uint32(p))
	}
	return &pb.LocalServicePortsResponse{Ports: ports}, nil
}

// localError gives err its Connect code, as local.proto's tables say: the
// error of a call the daemon's state does not allow, of each refusal of
// Leave and ResetPassword, and of a Join that finds no cluster to join. Any
// other error keeps the code of the Connect error it wraps, if any: Unknown
// otherwise.
func localError(err error) error {
	var state stateError
	code := connect.CodeOf(err)
	switch {
	case errors.As(err, &state),
		errors.Is(err, ErrNotLeaderEligible),
		errors.Is(err, ErrNoStore):
		code = connect.CodeFailedPrecondition
	case errors.Is(err, ErrLastEligible):
		code = connect.CodePermissionDenied
	case errors.Is(err, ErrNotLastEligible),
		errors.Is(err, errBadAddress):
		code = connect.CodeInvalidArgument
	case errors.Is(err, ErrHandoffTimeout):
		code = connect.CodeAborted
	case errors.Is(err, ErrNoLeaderAnswered),
		errors.Is(err, ErrNoLeader),
		errors.Is(err, ErrNotLeader):
		code = connect.CodeUnavailable
	case errors.Is(err, errNoClusterFound):
		code = connect.CodeNotFound
	case errors.Is(err, context.Canceled):
		code = connect.CodeCanceled
	case errors.Is(err, context.DeadlineExceeded):
		code = connect.CodeDeadlineExceeded
	}
	return connect.NewError(code, err.Error()).WithCause(err)
}
