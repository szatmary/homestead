package daemon

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/reflect/protoreflect"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/services"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/transport"
)

// The services keep the copies of the Cluster folders (spec §5.5), and they
// and other nodes reach each other through their daemons alone
// (services.proto):
//   - the services' calls to other nodes come to this node's port with the
//     TLS server name transport.ServicesServerName, the token, and the node
//     each is meant for (fromServices); a MirrorService call alone goes, over
//     the node client, to that node, under servicesPrefix;
//   - a node's MirrorService call under servicesPrefix, behind the peer
//     checks, goes to this node's services, naming the caller, and so does
//     its KVService or LogService call, from a node that holds the store
//     alone (intoServices);
//   - a node's ShareService call of a Cluster folder's share goes to this
//     node's services too (shareRouter); every other share is this node's
//     own.

// servicesPrefix is the path under which a node's port serves its services'
// MirrorService, KVService, LogService and RecipeService to other nodes: the
// path of each call is the procedure's after it.
const servicesPrefix = "/services"

// mirrorService describes MirrorService, whose calls alone the services
// make to other nodes' services, and take from them.
var mirrorService = pb.File_homestead_v1_peer_proto.Services().ByName("MirrorService")

// kvService describes KVService, which the daemon of a node that holds the
// store calls on the services in charge of the KV's folder (kv.go).
var kvService = pb.File_homestead_v1_services_proto.Services().ByName("KVService")

// logService describes LogService, which the daemon of a node that holds the
// store calls on the services in charge of the kept logs' folder.
var logService = pb.File_homestead_v1_services_proto.Services().ByName("LogService")

// recipeService describes RecipeService, which the daemon of a node that
// holds the store calls on the services in charge of the recipes' folder.
var recipeService = pb.File_homestead_v1_services_proto.Services().ByName("RecipeService")

// procedureOf reports whether path is the procedure of a method of service.
func procedureOf(service protoreflect.ServiceDescriptor, path string) bool {
	method, ok := strings.CutPrefix(path, "/"+string(service.FullName())+"/")
	return ok && service.Methods().ByName(protoreflect.Name(method)) != nil
}

// fromServices serves the services' calls to other nodes. Each must carry
// the token, or is Unauthenticated; be a MirrorService call, or is
// PermissionDenied; and name a member of the cluster in
// services.TargetNodeHeader, as canonical UUID text, or is InvalidArgument,
// or FailedPrecondition for a node that isn't one. It goes, without the
// token or that header, to the member, at the address this node knows of
// it, over the node client, under servicesPrefix (intoServices); one that
// can't be made is Unavailable, and logged by node, once until its error
// changes, and again once a call to the node is answered.
func (c *Core) fromServices() http.Handler {
	failures := failurelog.New[uuid.UUID](c.cfg.Log, slog.LevelWarn, "node")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := c.cfg.Services.Token()
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(services.TokenHeader)), []byte(token)) != 1 {
			writeError(w, r, connect.NewError(connect.CodeUnauthenticated, "daemon: the call carries no services token, or the wrong one"))
			return
		}
		if !procedureOf(mirrorService, r.URL.Path) {
			writeError(w, r, connect.Errorf(connect.CodePermissionDenied, "daemon: the services call other nodes' MirrorService alone, not %s", r.URL.Path))
			return
		}
		named := r.Header.Get(services.TargetNodeHeader)
		node, err := uuid.Parse(named)
		if err != nil || node.String() != named {
			writeError(w, r, connect.Errorf(connect.CodeInvalidArgument, "daemon: the services' call names no node in %s: %q", services.TargetNodeHeader, named))
			return
		}
		if _, member := c.view.member(node); !member {
			writeError(w, r, connect.Errorf(connect.CodeFailedPrecondition, "daemon: node %s, which the services' call names, isn't a member of this cluster", node))
			return
		}
		addr, known := c.addressOf(node)
		if !known {
			writeError(w, r, connect.Errorf(connect.CodeUnavailable, "daemon: no address is known for node %s, which the services' call names", node))
			return
		}
		forward(w, r, forwarding{
			what: "a services' call to node " + node.String(),
			to:   &url.URL{Scheme: "https", Host: addr, Path: servicesPrefix + r.URL.Path},
			next: callsTo{node: node, next: c.h3.Client.Transport},
			log:  c.cfg.Log,
			header: func(h http.Header) {
				h.Del(services.TokenHeader)
				h.Del(services.TargetNodeHeader)
			},
			failed:      func(err error) { failures.Failed(node, "daemon: the services' calls to a node fail", err) },
			worked:      func(*http.Response) { failures.Recovered(node, "daemon: the services' calls to a node work again") },
			unavailable: connectUnavailable,
		})
	})
}

// intoServices serves another node's MirrorService call to this node's
// services, under servicesPrefix, and its KVService, LogService or
// RecipeService call, if the calling node holds the store: a worker's
// certificate can't read the containers' secret values, nor their kept logs. It
// must be served behind the peer checks (transport.RequireNode), which name the
// caller. The call goes to the services through their port's client, which
// sends the token, naming the caller in services.CallerNodeHeader. A KVService
// or LogService call from a node that holds no store, which no node's daemon
// makes, is PermissionDenied, and logged at Warn, naming the node; a call of
// any other service is PermissionDenied; one the services can't be reached for,
// Unavailable, and logged once until its error changes, and again once a call
// is answered.
func (c *Core) intoServices() http.Handler {
	failures := failurelog.New[struct{}](c.cfg.Log, slog.LevelWarn, "")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		procedure := strings.TrimPrefix(r.URL.Path, servicesPrefix)
		caller, ok := transport.NodeFromContext(r.Context())
		if !ok {
			writeError(w, r, connect.NewError(connect.CodeInternal, "daemon: a call to the services names no calling node: it must be served behind transport.RequireNode"))
			return
		}
		switch {
		case procedureOf(mirrorService, procedure):
		case procedureOf(kvService, procedure), procedureOf(logService, procedure), procedureOf(recipeService, procedure):
			if !c.view.ranked(caller) {
				c.cfg.Log.Warn("daemon: a node's call of the services was refused: it holds no store", "node", c.nodeLabel(caller), "procedure", procedure)
				writeError(w, r, connect.NewError(connect.CodePermissionDenied, "daemon: refused: the calling node holds no store"))
				return
			}
		default:
			writeError(w, r, connect.Errorf(connect.CodePermissionDenied, "daemon: a node calls the services' MirrorService, KVService, LogService and RecipeService alone, not %s", procedure))
			return
		}
		forward(w, r, forwarding{
			what: "node " + caller.String() + "'s call to the services",
			to:   &url.URL{Scheme: c.servicesURL.Scheme, Host: c.servicesURL.Host, Path: procedure},
			next: c.cfg.Services.HTTP().Transport,
			log:  c.cfg.Log,
			header: func(h http.Header) {
				h.Del(services.TokenHeader)
				h.Set(services.CallerNodeHeader, caller.String())
			},
			failed:      func(err error) { failures.Failed(struct{}{}, "daemon: calls into the services fail", err) },
			worked:      func(*http.Response) { failures.Recovered(struct{}{}, "daemon: calls into the services work again") },
			unavailable: connectUnavailable,
		})
	})
}

// noServices refuses a call to or from the services on a worker, which runs
// none: FailedPrecondition.
var noServices = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, connect.NewError(connect.CodeFailedPrecondition, "daemon: this node is a worker, which runs no services"))
})

// forwarding is where forward sends a call, and how.
type forwarding struct {
	what   string            // the call, in an error
	to     *url.URL          // where it goes
	next   http.RoundTripper // makes it
	log    *slog.Logger      // of an answer that breaks as it is copied
	header func(http.Header) // sets its headers
	failed func(err error)   // as it can't be made
	// worked takes the answer, as the call is answered, before its body is
	// copied.
	worked func(*http.Response)
	// unavailable answers the call, in its protocol, as one that can't be
	// made, saying why: connectUnavailable, or registryUnavailable.
	unavailable func(w http.ResponseWriter, r *http.Request, why string)
}

// forward sends r as f says, and copies the answer to w, each of a stream's
// messages as it comes. A call that can't be made is answered as
// f.unavailable says. An answer that breaks as it is copied, as a stream's
// other end goes away midway, reaches the caller broken, and is logged at
// Info, as the call it was of: the caller is told, and tries again as it
// needs.
func forward(w http.ResponseWriter, r *http.Request, f forwarding) {
	proxy := &httputil.ReverseProxy{
		ErrorLog: slog.NewLogLogger(f.log.With("call", f.what).Handler(), slog.LevelInfo),
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = &url.URL{Scheme: f.to.Scheme, Host: f.to.Host, Path: f.to.Path, RawQuery: pr.In.URL.RawQuery}
			pr.Out.Host = ""
			f.header(pr.Out.Header)
		},
		Transport:     f.next,
		FlushInterval: -1, // a stream's messages go on as they come
		ModifyResponse: func(resp *http.Response) error {
			f.worked(resp)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil {
				return // the caller gave up: no one reads an answer
			}
			f.failed(err)
			f.unavailable(w, r, fmt.Sprintf("daemon: %s failed: %v", f.what, err))
		},
	}
	proxy.ServeHTTP(w, r)
}

// connectUnavailable answers a Connect call that can't be made, saying
// why: Unavailable.
func connectUnavailable(w http.ResponseWriter, r *http.Request, why string) {
	writeError(w, r, connect.NewError(connect.CodeUnavailable, why))
}

// errorWriter writes an error in the protocol the call came in.
var errorWriter = connecthttp.NewErrorWriter()

// writeError answers r with err, as a Connect handler would have.
func writeError(w http.ResponseWriter, r *http.Request, err *connect.Error) {
	// The error, if any, is the caller's connection failing, which no other
	// answer would reach either.
	_ = errorWriter.Write(w, r, err)
}

// shareRouter is ShareService as this node serves it to other nodes: a
// session of a Cluster folder's share goes to this node's services, which
// keep the copy in charge of it (spec §5.5), naming the caller in
// services.CallerNodeHeader; every other share is local's, this node's
// own, as are Check and Browse.
type shareRouter struct {
	local    pbconnect.ShareServiceHandler
	services pbconnect.ShareServiceClient

	mu             sync.Mutex
	clusterFolders map[string]bool // the share IDs of the Cluster folders, as canonical UUID text
}

var _ pbconnect.ShareServiceHandler = (*shareRouter)(nil)

// newShareRouter returns the ShareService of a node whose own shares local
// serves, and whose services supervisor keeps, which routes no share to
// the services until setClusterFolders.
func newShareRouter(local pbconnect.ShareServiceHandler, supervisor ServicesSupervisor) *shareRouter {
	asCaller := func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			caller, ok := transport.NodeFromContext(ctx)
			if !ok {
				return nil, connect.NewError(connect.CodeInternal, "daemon: a share call to the services names no calling node: it must be served behind transport.RequireNode")
			}
			info, ok := connect.CallInfoForClientContext(ctx)
			if !ok {
				return nil, fmt.Errorf("daemon: the call to %s has no call information to name its caller in", spec.Procedure)
			}
			info.RequestHeader().Set(services.CallerNodeHeader, caller.String())
			return next(ctx, spec)
		}
	}
	client := connect.NewClient(connecthttp.NewTransport(supervisor.HTTP(), supervisor.URL()), asCaller)
	return &shareRouter{local: local, services: pbconnect.NewShareServiceClient(client), clusterFolders: map[string]bool{}}
}

// setClusterFolders sets the share IDs of the Cluster folders, each of which goes
// to the services.
func (s *shareRouter) setClusterFolders(ids map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clusterFolders = ids
}

// toServices reports whether id is a Cluster folder's share, which the
// services serve.
func (s *shareRouter) toServices(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clusterFolders[id]
}

// answerOf returns the answer of another server that err, of a call this
// node made for a caller of its own, is, for that caller; false when the
// server gave none. Connect would hide one it takes for another server's,
// and answer Internal.
func answerOf(err error) (*connect.Error, bool) {
	e, ok := errors.AsType[*connect.Error](err)
	if !ok || !e.IsRemote() {
		return nil, false
	}
	return connect.NewError(e.Code(), e.Message()).WithCause(err), true
}

// fromTheServices is err, of a share call to the services, as the caller
// hears it: a refusal of theirs as they gave it, which tells a session that
// has ended from one that hasn't (NotFound), and any other failure, as of
// services that are restarting, Unavailable.
func fromTheServices(err error) error {
	if err == nil {
		return nil
	}
	if refused, ok := answerOf(err); ok {
		return refused
	}
	return connect.NewError(connect.CodeUnavailable, fmt.Sprintf("daemon: a share call to the services failed: %v", err)).WithCause(err)
}

func (s *shareRouter) Open(ctx context.Context, req *pb.ShareServiceOpenRequest) (*pb.ShareServiceOpenResponse, error) {
	if s.toServices(req.GetShareId()) {
		resp, err := s.services.Open(ctx, req)
		return resp, fromTheServices(err)
	}
	return s.local.Open(ctx, req)
}

func (s *shareRouter) Call(ctx context.Context, req *pb.ShareServiceCallRequest) (*pb.ShareServiceCallResponse, error) {
	if s.toServices(req.GetShareId()) {
		var connected atomic.Bool
		resp, err := s.services.Call(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
		}), req)
		if err != nil && !connected.Load() || storage.IsCallNotSent(err) {
			// The caller sends it again, and may in another session.
			return nil, storage.CallNotSent(fmt.Errorf("daemon: the services didn't take a share call: %w", err))
		}
		return resp, fromTheServices(err)
	}
	return s.local.Call(ctx, req)
}

func (s *shareRouter) AwaitStop(ctx context.Context, req *pb.ShareServiceAwaitStopRequest) (*pb.ShareServiceAwaitStopResponse, error) {
	if s.toServices(req.GetShareId()) {
		resp, err := s.services.AwaitStop(ctx, req)
		return resp, fromTheServices(err)
	}
	return s.local.AwaitStop(ctx, req)
}

func (s *shareRouter) Close(ctx context.Context, req *pb.ShareServiceCloseRequest) (*pb.ShareServiceCloseResponse, error) {
	if s.toServices(req.GetShareId()) {
		resp, err := s.services.Close(ctx, req)
		return resp, fromTheServices(err)
	}
	return s.local.Close(ctx, req)
}

func (s *shareRouter) Check(ctx context.Context, req *pb.ShareServiceCheckRequest) (*pb.ShareServiceCheckResponse, error) {
	return s.local.Check(ctx, req)
}

func (s *shareRouter) Browse(ctx context.Context, req *pb.ShareServiceBrowseRequest) (*pb.ShareServiceBrowseResponse, error) {
	return s.local.Browse(ctx, req)
}

// clusterShareIDs returns the share IDs of the Cluster folders of ws
// (records.ClusterShareID), as canonical UUID text.
func clusterShareIDs(ws []records.Workload) map[string]bool {
	ids := map[string]bool{}
	for _, w := range ws {
		for _, p := range w.Cluster {
			ids[records.ClusterShareID(w.Name, p).String()] = true
		}
	}
	return ids
}
