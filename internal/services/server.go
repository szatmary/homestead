// Package services is `homestead services`: the process inside the services
// container, homestead-services, which runs on each leader-eligible node
// from an image made of the node's own binary (spec §5.1). Its daemon
// starts it, and calls it on the one port it publishes, 127.0.0.1:7444,
// with the token it handed it (ServicesService, services.proto).
//
// The files split it:
//   - server.go: Run, the server, and ServicesService;
//   - token.go: the token every call carries;
//   - nodes.go: how the services and other nodes reach each other, through
//     their daemons;
//   - synced.go: the Synced folders the services keep, and their
//     MirrorService and ShareService;
//   - incharge.go: the runner of each copy in charge they keep;
//   - syncedcheck.go: the checks of what SetSynced names.
package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/transport"
)

// DaemonURL is the node's daemon as the services container reaches it: the
// host, as Podman names it in every container, at the daemon's port.
const DaemonURL = "https://host.containers.internal:7443"

// Config is what the services run with.
type Config struct {
	// DataDir is where the services keep their data: the container's
	// volume, homestead-services, mounted at /data.
	DataDir string
	// Token is what every call must carry in TokenHeader: the daemon's,
	// handed the container in HOMESTEAD_SERVICES_TOKEN.
	Token string
	// ImageTag is the tag of the image the services run from, which Status
	// answers: the first 16 hex digits of the sha256 of their own binary.
	ImageTag string
	// DaemonURL is the node's daemon as the container reaches it, https
	// at a host and port, through which the services reach every other
	// node; and ClusterCA the cluster CA certificate, PEM, which the
	// daemon's certificate is checked against, handed the container in
	// HOMESTEAD_CLUSTER_CA.
	DaemonURL string
	ClusterCA []byte
	Log       *slog.Logger
}

// check returns the daemon's host:port, which cfg.DaemonURL names, or an
// error naming the first field of cfg that is unset, or malformed: the
// token and the CA by the environment variables the container is handed
// them in.
func (cfg Config) check() (daemonAddr string, err error) {
	for _, f := range []struct {
		name  string
		unset bool
	}{
		{"HOMESTEAD_SERVICES_TOKEN", cfg.Token == ""},
		{"HOMESTEAD_CLUSTER_CA", len(cfg.ClusterCA) == 0},
	} {
		if f.unset {
			return "", fmt.Errorf("services: %s is not set", f.name)
		}
	}
	for _, f := range []struct {
		name  string
		unset bool
	}{
		{"DataDir", cfg.DataDir == ""},
		{"ImageTag", cfg.ImageTag == ""},
		{"DaemonURL", cfg.DaemonURL == ""},
		{"Log", cfg.Log == nil},
	} {
		if f.unset {
			return "", fmt.Errorf("services: Config.%s is required", f.name)
		}
	}
	u, err := url.Parse(cfg.DaemonURL)
	if err != nil {
		return "", fmt.Errorf("services: Config.DaemonURL: %w", err)
	}
	if _, _, err := net.SplitHostPort(u.Host); u.Scheme != "https" || err != nil || u.Path != "" {
		return "", fmt.Errorf("services: Config.DaemonURL is %q, not https at a host and port, with no path", cfg.DaemonURL)
	}
	return u.Host, nil
}

// Run serves the services on listen, host:port, until ctx ends, and
// returns nil then; or the error that stopped them: ":7444" in the
// container, which publishes it on the machine's 127.0.0.1 alone. They call
// other nodes through their daemon, at cfg.DaemonURL, which they check
// against cfg.ClusterCA (transport.ServicesClient).
func Run(ctx context.Context, listen string, cfg Config) error {
	daemonAddr, toDaemon, err := prepare(cfg, &net.Dialer{})
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("services: listen on %s: %w", listen, err)
	}
	return serve(ctx, ln, cfg, daemonAddr, toDaemon)
}

// Serve is Run, on ln, dialing the daemon through d: for tests that run
// the services on a network of their own. It closes ln.
func Serve(ctx context.Context, ln net.Listener, d transport.Dialer, cfg Config) error {
	daemonAddr, toDaemon, err := prepare(cfg, d)
	if err != nil {
		return errors.Join(err, ln.Close())
	}
	return serve(ctx, ln, cfg, daemonAddr, toDaemon)
}

// prepare checks cfg, and returns the daemon's host:port, and the client
// the services call it with, which dials through d.
func prepare(cfg Config, d transport.Dialer) (daemonAddr string, toDaemon http.RoundTripper, err error) {
	daemonAddr, err = cfg.check()
	if err != nil {
		return "", nil, err
	}
	daemon, err := transport.ServicesClient(d, cfg.ClusterCA, time.Now)
	if err != nil {
		return "", nil, fmt.Errorf("services: HOMESTEAD_CLUSTER_CA: %w", err)
	}
	return daemonAddr, daemon.Transport, nil
}

// serve serves the services on ln until ctx ends, and closes ln: behind the
// token check, ServicesService, and for the nodes the daemon names as
// callers (requireCaller), MirrorService and ShareService, whose streams
// may be compressed with zstd (transport.NodeCompression). Their calls to
// other nodes go through toDaemon, their daemon's client (throughDaemon),
// at daemonAddr, its host:port. cfg is checked.
func serve(ctx context.Context, ln net.Listener, cfg Config, daemonAddr string, toDaemon http.RoundTripper) error {
	synced := newSynced(cfg.DataDir, daemonAddr, &http.Client{Transport: throughDaemon{token: cfg.Token, next: toDaemon}}, cfg.Log)
	api := connect.NewServer(requireToken(cfg.Token))
	pbconnect.RegisterServicesServiceHandler(api, server{tag: cfg.ImageTag, synced: synced})
	nodes := connect.NewServer(requireToken(cfg.Token), requireCaller())
	pbconnect.RegisterMirrorServiceHandler(nodes, mirrorService{s: synced})
	pbconnect.RegisterShareServiceHandler(nodes, syncedShares{ShareServer: synced.shares})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, api)
	connecthttp.Mount(mux, nodes, transport.NodeCompression())
	calls := &callsUnderWay{reading: map[*readEnd]struct{}{}}
	// The streams of MirrorService send and receive at once: HTTP/2, which
	// the daemon speaks with no TLS on the machine's loopback (PortClient).
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	srv := &http.Server{Handler: calls.track(mux), Protocols: &protocols, ErrorLog: slog.NewLogLogger(cfg.Log.Handler(), slog.LevelWarn)}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	cfg.Log.Info("the services listen", "addr", ln.Addr().String(), "image_tag", cfg.ImageTag)
	select {
	case <-ctx.Done():
		// The copies close first, then the reading of every call under way,
		// so that each stream of another node's ends with an answer saying
		// its copy closed (storage.MirrorServer.Apply), not cut short; the
		// calls get stopGrace to end before the connections close.
		synced.close()
		calls.endReading()
		graceful, cancel := context.WithTimeout(context.Background(), stopGrace)
		defer cancel()
		if err := srv.Shutdown(graceful); err != nil {
			cfg.Log.Warn("services: calls under way didn't end as the services stopped: they are cut", "err", err)
		}
		err := srv.Close()
		<-served
		return err
	case err := <-served:
		synced.close()
		return fmt.Errorf("services: serve on %s: %w", ln.Addr(), err)
	}
}

// stopGrace is how long the calls under way get to end as the services
// stop, once their reading has ended, before their connections close.
const stopGrace = 5 * time.Second

// callsUnderWay keeps the request bodies of the calls under way, so that
// the services stopping end their reading: a stream's handler blocked
// reading its next request then returns, and answers.
type callsUnderWay struct {
	mu      sync.Mutex
	reading map[*readEnd]struct{}
	ended   bool
}

// readEnd is a call's request body, whose reading the services may end.
type readEnd struct {
	io.ReadCloser
	once sync.Once
	err  error
}

func (b *readEnd) Close() error {
	b.once.Do(func() { b.err = b.ReadCloser.Close() })
	return b.err
}

// track serves each call with next, keeping its request body until it
// returns; a call that comes once the reading has ended reads nothing.
func (c *callsUnderWay) track(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := &readEnd{ReadCloser: r.Body}
		c.mu.Lock()
		ended := c.ended
		if !ended {
			c.reading[body] = struct{}{}
		}
		c.mu.Unlock()
		if ended {
			_ = body.Close()
		}
		defer func() {
			c.mu.Lock()
			delete(c.reading, body)
			c.mu.Unlock()
		}()
		r.Body = body
		next.ServeHTTP(w, r)
	})
}

// endReading closes the request body of every call under way, and of
// every call after: a read of one fails at once.
func (c *callsUnderWay) endReading() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ended = true
	for body := range c.reading {
		_ = body.Close()
	}
}

// server is ServicesService.
type server struct {
	tag    string
	synced *synced
}

var _ pbconnect.ServicesServiceHandler = server{}

func (s server) Status(context.Context, *pb.ServicesStatusRequest) (*pb.ServicesStatusResponse, error) {
	return &pb.ServicesStatusResponse{ImageTag: s.tag, Positions: s.synced.positions()}, nil
}

func (s server) SetSynced(_ context.Context, req *pb.SetSyncedRequest) (*pb.SetSyncedResponse, error) {
	if err := s.synced.set(req); err != nil {
		return nil, err
	}
	return &pb.SetSyncedResponse{}, nil
}
