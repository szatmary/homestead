package daemon

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/quic-go/quic-go/http3"

	"github.com/szatmary/homestead/internal/transport"
)

// portServer is the servers of this node's one port for one run of the
// node's tasks (runRole): srv over TCP, and quic over QUIC, on UDP at the
// same port number; and pulls, of its loopback port, over plain HTTP, which
// nothing off the machine reaches. Each call they serve has the run's
// context, and so ends as the run does. Once the run has ended, stopPort
// stops them, and served then waits for every call and connection to end,
// before the node releases its store.
type portServer struct {
	srv    *http.Server
	quic   *http3.Server
	pulls  *http.Server
	served *inflight
}

// newPortServer returns the servers of this node's port, serving handler,
// and of its loopback port, serving pulls, for a run whose context is ctx.
func (c *Core) newPortServer(ctx context.Context, handler, pulls http.Handler) *portServer {
	served := newInflight()
	return &portServer{
		served: served,
		srv: &http.Server{
			Handler:   served.handler(handler),
			TLSConfig: transport.ServerTLS(c.nodeCertificate, c.webCertificate, c.chain, c.cfg.Log, c.cfg.Clock),
			ErrorLog:  transport.ServerErrorLog(c.cfg.Log, c.cfg.Clock),
			HTTP2:     transport.HTTP2Config(),
			// Each call ends when the run does, a stream included.
			BaseContext: func(net.Listener) context.Context { return ctx },
			ConnState:   served.connState,
		},
		quic: c.newQUICServer(ctx, served.handler(handler)),
		pulls: &http.Server{
			Handler:     served.handler(pulls),
			ErrorLog:    transport.ServerErrorLog(c.cfg.Log, c.cfg.Clock),
			BaseContext: func(net.Listener) context.Context { return ctx },
			ConnState:   served.connState,
		},
	}
}

// newQUICServer returns the QUIC server of this node's port, serving
// handler, for a run whose context is ctx: each call's context, which is its
// connection's, ends when ctx does too.
func (c *Core) newQUICServer(ctx context.Context, handler http.Handler) *http3.Server {
	srv := transport.QUICServer(transport.ServerTLS(c.nodeCertificate, c.webCertificate, c.chain, c.cfg.Log, c.cfg.Clock), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCtx, cancel := context.WithCancel(r.Context())
		defer cancel()
		defer context.AfterFunc(ctx, cancel)()
		handler.ServeHTTP(w, r.WithContext(callCtx))
	}))
	srv.Logger = c.cfg.Log
	return srv
}

// shutdownLimit bounds how long the end of a run waits for the calls its
// port serves to end on their own before it cuts their connections
// (stopPort). Each call's context is the run's, which has ended, so a call
// that heeds it ends at once: the limit only bounds one that does not. A role
// change waits for it, so it is a small part of HandoffTimeout, 30 seconds.
const shutdownLimit = 5 * time.Second

// stopPort stops p, the servers of this node's port for a run that has
// ended. It stops the TCP server gracefully (http.Server.Shutdown): it closes
// the listener and the idle connections, and lets each call under way end,
// as its context tells it to, and write its last frames: a Watch its clean
// end of stream, a unary call its code. A call still under way once
// shutdownLimit has passed does not heed its context. stopPort then says so
// at Warn, and cuts every connection (http.Server.Close). The call runs on,
// and served still waits for it to return. It then closes the QUIC server,
// and every connection to it at once (http3.Server.Close). It stops the
// loopback port's server as it does the TCP one. Any other failure is an
// error.
func (c *Core) stopPort(p *portServer) error {
	return errors.Join(c.stopTCP(p.srv), p.quic.Close(), c.stopTCP(p.pulls))
}

// stopTCP stops srv, a TCP server of this node's ports, as stopPort says.
func (c *Core) stopTCP(srv *http.Server) error {
	ctx, cancel := c.withTimeout(context.Background(), shutdownLimit)
	defer cancel()
	// Shutdown ends with ctx's error only when the limit has passed: cancel
	// runs only once it has returned.
	if err := srv.Shutdown(ctx); !errors.Is(err, context.Canceled) {
		return err
	}
	c.cfg.Log.Warn("a call to this node's port did not end within the shutdown limit after its run ended: its connection is cut, and the run's end waits for the call to return", "limit", shutdownLimit)
	return srv.Close()
}
