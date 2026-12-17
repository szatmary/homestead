package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// The local socket (spec §5, "Local commands") is how this machine's own
// commands call the daemon: LocalService, as plain HTTP, on a Unix socket in
// the data directory, mode 0600, in a directory others may at most search
// (nodefiles.PrepareDir), so that only the daemon's account and root reach
// it. Reaching it is the credential: no call takes a login.

// listenLocal listens on the local socket in dir (nodefiles.ListenSocket).
func listenLocal(dir string) (net.Listener, error) {
	return nodefiles.ListenSocket(nodefiles.SocketPath(dir))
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
	list, listed := l.d.ports()
	if !listed {
		return nil, connect.NewError(connect.CodeUnavailable, "no list of containers yet")
	}
	var ports []uint32
	for _, p := range list {
		ports = append(ports, uint32(p))
	}
	return &pb.LocalServicePortsResponse{Ports: ports}, nil
}

func (l localService) Devices(context.Context, *pb.LocalServiceDevicesRequest) (*pb.LocalServiceDevicesResponse, error) {
	list, listed := l.d.shares()
	if !listed {
		return nil, connect.NewError(connect.CodeUnavailable, "no list of containers yet")
	}
	var shares []*pb.DeviceRecord
	for _, s := range list {
		shares = append(shares, devices.ShareToProto(s))
	}
	return &pb.LocalServiceDevicesResponse{Shares: shares}, nil
}

func (l localService) ShareFolders(context.Context, *pb.LocalServiceShareFoldersRequest) (*pb.LocalServiceShareFoldersResponse, error) {
	folders, err := l.d.shareFolders()
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err.Error())
	}
	return &pb.LocalServiceShareFoldersResponse{Folders: folders}, nil
}

// SecretValue gives the value of a secret, as this node has it
// (secretValues), if a container in its list names it
// (Reconciler.NamesSecret): NotFound when none does, as on a node that is
// not a member, which runs none; Unavailable on a member with no list yet;
// FailedPrecondition when this node has no value. No error holds a value.
func (l localService) SecretValue(_ context.Context, req *pb.LocalServiceSecretValueRequest) (*pb.LocalServiceSecretValueResponse, error) {
	name := req.GetName()
	notUsed := connect.NewError(connect.CodeNotFound, "no container on this node uses "+name)
	core, err := l.d.member("SecretValue")
	if err != nil {
		return nil, notUsed
	}
	named, listed := core.reconciler.NamesSecret(name)
	switch {
	case !listed:
		return nil, connect.NewError(connect.CodeUnavailable, "no list of containers yet")
	case !named:
		return nil, notUsed
	}
	value, _, ok := core.secretValues.Value(name)
	if !ok {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "no value yet for "+name)
	}
	return &pb.LocalServiceSecretValueResponse{Value: value}, nil
}

// localError gives err its Connect code, as local.proto's tables say: the
// error of a call the daemon's state does not allow, of each refusal of
// Leave and ResetPassword, and of a Join that finds no cluster to join. A
// Leave refused as this node's Synced containers didn't move off it first
// is answered as join.NotMovedError says, with its few words alone. Any
// other error keeps the code of the Connect error it wraps, if any: Unknown
// otherwise.
func localError(err error) error {
	if nm, ok := errors.AsType[*join.NotMovedError](err); ok {
		return nm.ConnectError()
	}
	var state stateError
	code := connect.CodeOf(err)
	switch {
	case errors.As(err, &state),
		errors.Is(err, ErrNotLeaderEligible),
		errors.Is(err, ErrNoStore),
		errors.Is(err, join.ErrNeedsPodman):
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
