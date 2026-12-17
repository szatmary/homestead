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
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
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
	// Listen is the address the services listen on, host:port: ":7444" in
	// the container, which publishes it on the machine's 127.0.0.1 alone.
	Listen string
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

// check returns an error naming the first field of cfg that is unset: the
// token and the CA by the environment variables the container is handed
// them in.
func (cfg Config) check() error {
	for _, f := range []struct {
		name  string
		unset bool
	}{
		{"HOMESTEAD_SERVICES_TOKEN", cfg.Token == ""},
		{"HOMESTEAD_CLUSTER_CA", len(cfg.ClusterCA) == 0},
	} {
		if f.unset {
			return fmt.Errorf("services: %s is not set", f.name)
		}
	}
	for _, f := range []struct {
		name  string
		unset bool
	}{
		{"DataDir", cfg.DataDir == ""},
		{"Listen", cfg.Listen == ""},
		{"ImageTag", cfg.ImageTag == ""},
		{"DaemonURL", cfg.DaemonURL == ""},
		{"Log", cfg.Log == nil},
	} {
		if f.unset {
			return fmt.Errorf("services: Config.%s is required", f.name)
		}
	}
	_, err := cfg.daemonAddr()
	return err
}

// daemonAddr returns the host:port of cfg.DaemonURL, or why it names none.
func (cfg Config) daemonAddr() (string, error) {
	u, err := url.Parse(cfg.DaemonURL)
	if err != nil {
		return "", fmt.Errorf("services: Config.DaemonURL: %w", err)
	}
	if _, _, err := net.SplitHostPort(u.Host); u.Scheme != "https" || err != nil || u.Path != "" {
		return "", fmt.Errorf("services: Config.DaemonURL is %q, not https at a host and port, with no path", cfg.DaemonURL)
	}
	return u.Host, nil
}

// Run serves the services on cfg.Listen until ctx ends, and returns nil
// then; or the error that stopped them. They call other nodes through their
// daemon, at cfg.DaemonURL, which they check against cfg.ClusterCA
// (transport.ServicesClient).
func Run(ctx context.Context, cfg Config) error {
	if err := cfg.check(); err != nil {
		return err
	}
	daemon, err := transport.ServicesClient(&net.Dialer{}, cfg.ClusterCA, time.Now)
	if err != nil {
		return fmt.Errorf("services: HOMESTEAD_CLUSTER_CA: %w", err)
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("services: listen on %s: %w", cfg.Listen, err)
	}
	return serve(ctx, ln, cfg, daemon.Transport)
}

// serve serves the services on ln until ctx ends, and closes ln: behind the
// token check, ServicesService, and for the nodes the daemon names as
// callers (requireCaller), MirrorService and ShareService, whose streams
// may be compressed with zstd (transport.NodeCompression). Their calls to
// other nodes go through toDaemon, their daemon's client (throughDaemon).
// cfg is checked.
func serve(ctx context.Context, ln net.Listener, cfg Config, toDaemon http.RoundTripper) error {
	daemonAddr, err := cfg.daemonAddr()
	if err != nil {
		return err
	}
	synced := newSynced(cfg.DataDir, daemonAddr, &http.Client{Transport: throughDaemon{token: cfg.Token, next: toDaemon}}, cfg.Log)
	api := connect.NewServer(requireToken(cfg.Token))
	pbconnect.RegisterServicesServiceHandler(api, server{tag: cfg.ImageTag, synced: synced})
	nodes := connect.NewServer(requireToken(cfg.Token), requireCaller())
	pbconnect.RegisterMirrorServiceHandler(nodes, mirrorService{s: synced})
	pbconnect.RegisterShareServiceHandler(nodes, syncedShares{ShareServer: synced.shares})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, api)
	connecthttp.Mount(mux, nodes, transport.NodeCompression())
	// The streams of MirrorService send and receive at once: HTTP/2, which
	// the daemon speaks with no TLS on the machine's loopback (PortClient).
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	srv := &http.Server{Handler: mux, Protocols: &protocols, ErrorLog: slog.NewLogLogger(cfg.Log.Handler(), slog.LevelWarn)}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	cfg.Log.Info("the services listen", "addr", ln.Addr().String(), "image_tag", cfg.ImageTag)
	select {
	case <-ctx.Done():
		err := srv.Close()
		<-served
		synced.close()
		return err
	case err := <-served:
		synced.close()
		return fmt.Errorf("services: serve on %s: %w", ln.Addr(), err)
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
