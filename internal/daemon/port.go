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
// nothing off the machine reaches. Each call srv and pulls serve has the
// run's context, and so ends as the run does; those of quic, the nodes' file
// calls among them, end once endQUIC is called, which stopPort does. Once
// the run has ended, stopPort stops them, and served then waits for every
// call and connection to end, before the node releases its store.
type portServer struct {
	srv     *http.Server
	quic    *http3.Server
	endQUIC context.CancelFunc
	pulls   *http.Server
	served  *inflight
}

// newPortServer returns the servers of this node's port, serving handler,
// and of its loopback port, serving pulls, for a run whose context is ctx.
func (c *Core) newPortServer(ctx context.Context, handler, pulls http.Handler) *portServer {
	served := newInflight()
	quicCalls, endQUIC := context.WithCancel(context.WithoutCancel(ctx))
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
		quic:    c.newQUICServer(quicCalls, served.handler(handler)),
		endQUIC: endQUIC,
		pulls: &http.Server{
			Handler:     served.handler(pulls),
			ErrorLog:    transport.ServerErrorLog(c.cfg.Log, c.cfg.Clock),
			BaseContext: func(net.Listener) context.Context { return ctx },
			ConnState:   served.connState,
		},
	}
}

// newQUICServer returns the QUIC server of this node's port, serving
// handler: each call's context, which is its connection's, ends when ctx
// does too, and so does the reading of its body, which a stream passed on to
// the services blocks in, whatever its context.
func (c *Core) newQUICServer(ctx context.Context, handler http.Handler) *http3.Server {
	srv := transport.QUICServer(transport.ServerTLS(c.nodeCertificate, c.webCertificate, c.chain, c.cfg.Log, c.cfg.Clock), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCtx, cancel := context.WithCancel(r.Context())
		defer cancel()
		defer context.AfterFunc(ctx, func() {
			cancel()
			_ = r.Body.Close() // it only tells the caller to send no more
		})()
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
// and served still waits for it to return. It stops the loopback port's
// server as it does the TCP one, and meanwhile the QUIC server (stopQUIC),
// as final says: whether the node stops, rather than one of its runs. Any
// other failure is an error.
func (c *Core) stopPort(p *portServer, final bool) error {
	quic := make(chan error, 1)
	go func() { quic <- c.stopQUIC(p, final) }()
	return errors.Join(c.stopTCP(p.srv), c.stopTCP(p.pulls), <-quic)
}

// shareCallsLimit bounds how long a node that stops waits for the file calls
// other nodes have running in its shares. With the notices after it
// (storage.ShareServer.Stop) and shutdownLimit, the shutdown steps take 25
// seconds at most of what systemd (90 seconds, or 45 on some systems) and
// launchd (service.launchdPlist) give the daemon. That bounds those steps,
// not a file call stuck in the file system.
const shareCallsLimit = 10 * time.Second

// stopQUIC ends the calls to p's QUIC server, and closes it. As a run ends,
// it does both at once: the share sessions are the Core's, and the nodes'
// calls go on in them over the next run's port. As the node stops, which
// ends the sessions, the share server first finishes its calls, and tells
// each node which of them ran (storage.ShareServer.Stop); the connections
// close once their last answers are delivered, or after shutdownLimit.
func (c *Core) stopQUIC(p *portServer, final bool) error {
	if !final {
		p.endQUIC()
		return p.quic.Close()
	}
	calls, cancel := c.withTimeout(context.Background(), shareCallsLimit)
	defer cancel()
	c.shares.Stop(calls)
	p.endQUIC()
	delivered, cancel := c.withTimeout(context.Background(), shutdownLimit)
	defer cancel()
	// It ends with delivered's error, context.Canceled, only when the limit
	// has passed, as for a node cut off: it has then closed all the same.
	if err := p.quic.Shutdown(delivered); !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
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
