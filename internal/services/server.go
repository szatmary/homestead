// Package services is `homestead services`: the process inside the services
// container, homestead-services, which runs on each leader-eligible node
// from an image made of the node's own binary (spec §5.1). Its daemon
// starts it, and calls it on the one port it publishes, 127.0.0.1:7444,
// over TLS with the certificate it made for them, and the token it handed
// them (ServicesService, services.proto).
//
// The files split it:
//   - server.go: Run, the server, and ServicesService;
//   - port.go: the port's certificate, and the token every call carries;
//   - datasize.go: how much data the services keep, as Status says;
//   - nodes.go: how the services and other nodes reach each other, through
//     their daemons;
//   - clusterfolders.go: the Cluster folders the services keep, and their
//     MirrorService and ShareService;
//   - incharge.go: the runner of each copy in charge they keep;
//   - clustercheck.go: the checks of what SetClusterFolders names;
//   - registry.go: the cluster's registry, which they serve from their copy
//     in charge of its Cluster folder;
//   - kv.go: the KV, the containers' secret values, which they serve from
//     their copy in charge of its Cluster folder;
//   - logstore.go: the kept logs, the containers' log lines, which they
//     serve from their copy in charge of their Cluster folder;
//   - recipes.go: the image recipes, git repositories they serve from their
//     copy in charge of their Cluster folder, through folderfs.go;
//   - clusterfiles.go: a system Cluster folder, the registry's, the KV's,
//     the logs' or the recipes', as the services read and write it.
package services

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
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
	// TLS is the certificate the services serve their port with, and its
	// key, PEM (MakePortCertificate): the daemon's, which its client
	// accepts alone, handed the container in HOMESTEAD_SERVICES_TLS.
	TLS []byte
	// ImageTag is the tag of the image the services run from, which Status
	// answers: the first 16 hex digits of the sha256 of their own binary.
	ImageTag string
	// Version is the services' build, which Status answers: Main.Version
	// of their binary's build information.
	Version string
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
// token, the port's certificate and the CA by the environment variables the
// container is handed them in.
func (cfg Config) check() (daemonAddr string, err error) {
	for _, f := range []struct {
		name  string
		unset bool
	}{
		{"HOMESTEAD_SERVICES_TOKEN", cfg.Token == ""},
		{"HOMESTEAD_SERVICES_TLS", len(cfg.TLS) == 0},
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
		{"Version", cfg.Version == ""},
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
	l, err := prepare(cfg, &net.Dialer{})
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("services: listen on %s: %w", listen, err)
	}
	return serve(ctx, ln, cfg, l)
}

// Serve is Run, on ln, dialing the daemon through d: for tests that run
// the services on a network of their own. It closes ln.
func Serve(ctx context.Context, ln net.Listener, d transport.Dialer, cfg Config) error {
	l, err := prepare(cfg, d)
	if err != nil {
		return errors.Join(err, ln.Close())
	}
	return serve(ctx, ln, cfg, l)
}

// link is how the services serve their port, and reach their daemon, as
// prepare reads it from a Config.
type link struct {
	cert       tls.Certificate   // the port's
	daemonAddr string            // the daemon's host:port
	toDaemon   http.RoundTripper // the client the services call their daemon with
}

// prepare checks cfg, and returns its link, whose client of the daemon
// dials through d.
func prepare(cfg Config, d transport.Dialer) (link, error) {
	daemonAddr, err := cfg.check()
	if err != nil {
		return link{}, err
	}
	cert, err := ParsePortCertificate(cfg.TLS)
	if err != nil {
		return link{}, fmt.Errorf("services: HOMESTEAD_SERVICES_TLS: %w", err)
	}
	daemon, err := transport.ServicesClient(d, cfg.ClusterCA, time.Now)
	if err != nil {
		return link{}, fmt.Errorf("services: HOMESTEAD_CLUSTER_CA: %w", err)
	}
	return link{cert: cert, daemonAddr: daemonAddr, toDaemon: daemon.Transport}, nil
}

// serve serves the services on ln, over TLS with l's certificate, HTTP/2 alone,
// until ctx ends, and closes ln: behind the token check, ServicesService,
// KVService, LogService, RecipeService, the cluster's registry at /v2/, and for
// the nodes the daemon names as callers (requireCaller), MirrorService and
// ShareService, whose streams may be compressed with zstd
// (transport.NodeCompression). Their calls to other nodes go through l's client
// of their daemon (throughDaemon), at its host:port. cfg is checked.
func serve(ctx context.Context, ln net.Listener, cfg Config, l link) error {
	clusterFolders := newClusterFolders(cfg.DataDir, l.daemonAddr, &http.Client{Transport: throughDaemon{token: cfg.Token, next: l.toDaemon}}, cfg.Log)
	registry := newClusterRegistry(clusterFolders, cfg.Log)
	sweeping, stopSweeping := context.WithCancel(ctx)
	swept := make(chan struct{})
	go func() {
		defer close(swept)
		ticks := time.NewTicker(sweepInterval)
		defer ticks.Stop()
		registry.sweep(sweeping, ticks.C)
	}()
	// The sweeps stop before the copies close, so that none fails on a copy
	// closed under it.
	closeCopies := func() {
		stopSweeping()
		<-swept
		clusterFolders.close()
	}
	size := newDataSize(cfg.DataDir, cfg.Log)
	measuring, stopMeasuring := context.WithCancel(ctx)
	measured := make(chan struct{})
	go func() {
		defer close(measured)
		size.run(measuring)
	}()
	defer func() {
		stopMeasuring()
		<-measured
	}()
	api := connect.NewServer(requireToken(cfg.Token))
	pbconnect.RegisterServicesServiceHandler(api, server{tag: cfg.ImageTag, version: cfg.Version, size: size, clusterFolders: clusterFolders})
	pbconnect.RegisterKVServiceHandler(api, kvService{clusterFolders: clusterFolders})
	pbconnect.RegisterRecipeServiceHandler(api, &recipeService{clusterFolders: clusterFolders})
	pbconnect.RegisterLogServiceHandler(api, newLogService(clusterFolders))
	nodes := connect.NewServer(requireToken(cfg.Token), requireCaller())
	pbconnect.RegisterMirrorServiceHandler(nodes, mirrorService{s: clusterFolders})
	pbconnect.RegisterShareServiceHandler(nodes, clusterShares{ShareServer: clusterFolders.shares})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, api)
	connecthttp.Mount(mux, nodes, transport.NodeCompression())
	mux.Handle("/v2/", requireRegistryToken(cfg.Token, registry))
	calls := &callsUnderWay{reading: map[*readEnd]struct{}{}}
	// The streams of MirrorService send and receive at once: HTTP/2, over
	// TLS, which the daemon's client speaks alone (PortClient).
	var protocols http.Protocols
	protocols.SetHTTP2(true)
	srv := &http.Server{
		Handler:   calls.track(mux),
		TLSConfig: transport.ServicesPortTLS(l.cert),
		HTTP2:     transport.HTTP2Config(),
		Protocols: &protocols,
		ErrorLog:  slog.NewLogLogger(cfg.Log.Handler(), slog.LevelWarn),
	}
	served := make(chan error, 1)
	go func() { served <- srv.ServeTLS(ln, "", "") }()
	cfg.Log.Info("the services listen", "addr", ln.Addr().String(), "image_tag", cfg.ImageTag)
	select {
	case <-ctx.Done():
		// The share sessions finish first, while their nodes can still ask
		// which of their calls ran (storage.ShareServer.Stop). Then the
		// copies close, and then the reading of every call under way, so
		// that each stream of another node's ends with an answer saying its
		// copy closed (storage.MirrorServer.Apply), not cut short; the
		// calls get stopGrace to end before the connections close.
		finish, finished := context.WithTimeout(context.Background(), shareCallsLimit)
		clusterFolders.shares.Stop(finish)
		finished()
		closeCopies()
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
		closeCopies()
		return fmt.Errorf("services: serve on %s: %w", ln.Addr(), err)
	}
}

// shareCallsLimit is how long the file calls running in the share sessions
// get to end as the services stop.
const shareCallsLimit = 10 * time.Second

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
	once  sync.Once
	err   error
	ended atomic.Bool // by the services (end)
}

// errReadingEnded is the read error of a call's body whose reading the
// services ended as they stop.
var errReadingEnded = errors.New("services: the services stop, and read no more")

// Read reads the body. A read that fails once the services ended the
// reading fails with errReadingEnded, which a handler can tell from its
// caller's failure.
func (b *readEnd) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && b.ended.Load() {
		err = fmt.Errorf("%w: %w", errReadingEnded, err)
	}
	return n, err
}

func (b *readEnd) Close() error {
	b.once.Do(func() { b.err = b.ReadCloser.Close() })
	return b.err
}

// end ends the reading of the body.
func (b *readEnd) end() {
	b.ended.Store(true)
	_ = b.Close()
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
			body.end()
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

// endReading ends the reading of the request body of every call under way,
// and of every call after (readEnd.end): a read of one fails at once.
func (c *callsUnderWay) endReading() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ended = true
	for body := range c.reading {
		body.end()
	}
}

// server is ServicesService.
type server struct {
	tag, version   string
	size           *dataSize
	clusterFolders *clusterFolders
}

var _ pbconnect.ServicesServiceHandler = server{}

func (s server) Status(context.Context, *pb.ServicesStatusRequest) (*pb.ServicesStatusResponse, error) {
	return &pb.ServicesStatusResponse{ImageTag: s.tag, Version: s.version, DataBytes: s.size.get(), Positions: s.clusterFolders.positions()}, nil
}

func (s server) SetClusterFolders(_ context.Context, req *pb.SetClusterFoldersRequest) (*pb.SetClusterFoldersResponse, error) {
	if err := s.clusterFolders.set(req); err != nil {
		return nil, err
	}
	return &pb.SetClusterFoldersResponse{}, nil
}
