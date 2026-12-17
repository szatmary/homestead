// Package services is `homestead services`: the process inside the services
// container, homestead-services, which runs on each leader-eligible node
// from an image made of the node's own binary (spec §5.1). Its daemon
// starts it, and calls it on the one port it publishes, 127.0.0.1:7444,
// with the token it handed it (ServicesService, services.proto).
//
// The files split it:
//   - server.go: Run, the server, and ServicesService;
//   - token.go: the token every call carries.
package services

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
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
	// DaemonURL is the node's daemon as the container reaches it, and
	// ClusterCA the cluster CA certificate, PEM, which the daemon's
	// certificate is checked against, handed the container in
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
	return nil
}

// Run serves the services on cfg.Listen until ctx ends, and returns nil
// then; or the error that stopped them.
func Run(ctx context.Context, cfg Config) error {
	if err := cfg.check(); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("services: listen on %s: %w", cfg.Listen, err)
	}
	return serve(ctx, ln, cfg)
}

// serve serves ServicesService, behind the token check, on ln until ctx
// ends, and closes ln.
func serve(ctx context.Context, ln net.Listener, cfg Config) error {
	rpc := connect.NewServer(requireToken(cfg.Token))
	pbconnect.RegisterServicesServiceHandler(rpc, server{tag: cfg.ImageTag})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	srv := &http.Server{Handler: mux, ErrorLog: slog.NewLogLogger(cfg.Log.Handler(), slog.LevelWarn)}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	cfg.Log.Info("the services listen", "addr", ln.Addr().String(), "image_tag", cfg.ImageTag)
	select {
	case <-ctx.Done():
		err := srv.Close()
		<-served
		return err
	case err := <-served:
		return fmt.Errorf("services: serve on %s: %w", ln.Addr(), err)
	}
}

// server is ServicesService.
type server struct {
	tag string
}

var _ pbconnect.ServicesServiceHandler = server{}

func (s server) Status(context.Context, *pb.ServicesStatusRequest) (*pb.ServicesStatusResponse, error) {
	return &pb.ServicesStatusResponse{ImageTag: s.tag}, nil
}
