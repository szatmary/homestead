package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/transport"
)

// The services and other nodes reach each other through their daemons
// alone (services.proto): a daemon serves its services the calls of other
// nodes that passed its peer checks, naming the caller in CallerNodeHeader,
// and makes their calls to other nodes, at the node TargetNodeHeader names.
// Both headers go with the token, which only the daemon and its services
// hold.

// CallerNodeHeader names the node, as canonical UUID text, that made a call
// the daemon serves its services: the services answer it as a daemon
// answers that node.
const CallerNodeHeader = "Homestead-Caller-Node"

// TargetNodeHeader names the node, as canonical UUID text, that a call the
// services make through their daemon is meant for: the daemon makes it to
// that node.
const TargetNodeHeader = "Homestead-Target-Node"

// requireCaller names the node that CallerNodeHeader names as the caller of
// each call (transport.WithCallingNode), and refuses a call that names
// none, or not as canonical UUID text, as InvalidArgument. It runs behind
// requireToken: only the daemon names a caller.
func requireCaller() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			info, ok := connect.CallInfoForServerContext(ctx)
			if !ok {
				return errors.New("services: the call has no call information to read its caller from")
			}
			named := info.RequestHeader().Get(CallerNodeHeader)
			id, err := uuid.Parse(named)
			if err != nil || id.String() != named {
				return connect.Errorf(connect.CodeInvalidArgument, "services: the call names no calling node in %s: %q", CallerNodeHeader, named)
			}
			return next(transport.WithCallingNode(ctx, id), spec, stream)
		}
	}
}

// throughDaemon is a RoundTripper that sends each call of the services to
// another node through next, their daemon's client, with the token, naming
// in TargetNodeHeader the node the call names (transport.WithPeer). A call
// that names no node is an error, and is never sent.
type throughDaemon struct {
	token string
	next  http.RoundTripper
}

func (t throughDaemon) RoundTrip(req *http.Request) (*http.Response, error) {
	node, ok := transport.PeerOf(req.Context())
	if !ok {
		if req.Body != nil {
			_ = req.Body.Close() // a RoundTripper closes the body, even on an error
		}
		return nil, fmt.Errorf("services: the call to %s names no node: name it with transport.WithPeer", req.URL.Path)
	}
	req = req.Clone(req.Context())
	req.Header.Set(TokenHeader, t.token)
	req.Header.Set(TargetNodeHeader, node.String())
	return t.next.RoundTrip(req)
}
