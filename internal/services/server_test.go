package services

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
)

const (
	testToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testTag   = "ba7816bf8f01cfea"
	// testDaemonAddr is the daemon's host:port, as testConfig names it.
	testDaemonAddr = "host.containers.internal:7443"
)

// testConfig is the configuration of services that these tests run.
func testConfig(t *testing.T) Config {
	return Config{
		DataDir:   t.TempDir(),
		Token:     testToken,
		ImageTag:  testTag,
		DaemonURL: "https://" + testDaemonAddr,
		ClusterCA: []byte("-----BEGIN CERTIFICATE-----\n-----END CERTIFICATE-----\n"),
		Log:       slog.New(slog.DiscardHandler),
	}
}

// running runs services with cfg on a port of loopback's own until the test
// ends, and returns a client of them that sends token, none if empty.
func running(t *testing.T, cfg Config, token string) pbconnect.ServicesServiceClient {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, ln, cfg, testDaemonAddr, noDaemon{}) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve returned %v once its context ended, want nil", err)
		}
	})
	var interceptors []connect.ClientInterceptor
	if token != "" {
		interceptors = append(interceptors, func(next connect.ClientFunc) connect.ClientFunc {
			return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
				info, _ := connect.CallInfoForClientContext(ctx)
				info.RequestHeader().Set(TokenHeader, token)
				return next(ctx, spec)
			}
		})
	}
	return pbconnect.NewServicesServiceClient(connect.NewClient(connecthttp.NewTransport(http.DefaultClient, "http://"+ln.Addr().String()), interceptors...))
}

// noDaemon is the daemon of services that never call another node.
type noDaemon struct{}

func (noDaemon) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("these services have no daemon to call other nodes through")
}

// A call that carries no token is refused: the services' port answers every
// account on the machine, and only the daemon holds the token.
func TestCallsWithoutTheTokenAreRefused(t *testing.T) {
	client := running(t, testConfig(t), "")
	_, err := client.Status(t.Context(), &pb.ServicesStatusRequest{})
	if code := connect.CodeOf(err); code != connect.CodeUnauthenticated {
		t.Errorf("Status with no token = %v (%v), want Unauthenticated", err, code)
	}
}

func TestCallsWithAWrongTokenAreRefused(t *testing.T) {
	client := running(t, testConfig(t), strings.Repeat("f", len(testToken)))
	_, err := client.Status(t.Context(), &pb.ServicesStatusRequest{})
	if code := connect.CodeOf(err); code != connect.CodeUnauthenticated {
		t.Errorf("Status with a wrong token = %v (%v), want Unauthenticated", err, code)
	}
}

// Status answers the tag of the image the services run from, which the
// daemon compares with the binary it imports.
func TestStatusAnswersTheImageTag(t *testing.T) {
	client := running(t, testConfig(t), testToken)
	resp, err := client.Status(t.Context(), &pb.ServicesStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetImageTag() != testTag {
		t.Errorf("Status().ImageTag = %q, want %q", resp.GetImageTag(), testTag)
	}
}

// Services run without a token would answer no call: Run refuses, naming
// the environment variable the container is handed it in.
func TestRunNeedsAToken(t *testing.T) {
	cfg := testConfig(t)
	cfg.Token = ""
	const says = "HOMESTEAD_SERVICES_TOKEN is not set"
	if err := Run(t.Context(), "127.0.0.1:0", cfg); err == nil || !strings.Contains(err.Error(), says) {
		t.Errorf("Run with no token = %v, want an error saying %q", err, says)
	}
}

// Without the cluster CA, the services could not check their daemon: Run
// refuses, naming the environment variable.
func TestRunNeedsTheClusterCA(t *testing.T) {
	cfg := testConfig(t)
	cfg.ClusterCA = nil
	const says = "HOMESTEAD_CLUSTER_CA is not set"
	if err := Run(t.Context(), "127.0.0.1:0", cfg); err == nil || !strings.Contains(err.Error(), says) {
		t.Errorf("Run with no cluster CA = %v, want an error saying %q", err, says)
	}
}
