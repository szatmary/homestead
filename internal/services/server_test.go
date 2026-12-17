package services

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/transport"
)

const (
	testToken   = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testTag     = "ba7816bf8f01cfea"
	testVersion = "v0.0.0-20261201090000-0123456789ab"
	// testDaemonAddr is the daemon's host:port, as testConfig names it.
	testDaemonAddr = "host.containers.internal:7443"
)

// testTLS is the certificate of the port of the services these tests run,
// and its key, as PEM, and testCert the two, parsed.
var testTLS, testCert = func() ([]byte, tls.Certificate) {
	data, err := MakePortCertificate(time.Now())
	if err != nil {
		panic(err)
	}
	cert, err := ParsePortCertificate(data)
	if err != nil {
		panic(err)
	}
	return data, cert
}()

// testPortClient is a client of the port of the services these tests run,
// as their daemon's, which sends the token.
func testPortClient() *http.Client {
	return PortClient(testToken, testCert.Certificate[0], &net.Dialer{})
}

// testLink is the link of services that these tests run, whose daemon
// toDaemon stands for.
func testLink(toDaemon http.RoundTripper) link {
	return link{cert: testCert, daemonAddr: testDaemonAddr, toDaemon: toDaemon}
}

// testConfig is the configuration of services that these tests run.
func testConfig(t *testing.T) Config {
	return Config{
		DataDir:   t.TempDir(),
		Token:     testToken,
		TLS:       testTLS,
		ImageTag:  testTag,
		Version:   testVersion,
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
	go func() { done <- serve(ctx, ln, cfg, testLink(noDaemon{})) }()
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
	port := transport.ServicesPortClient(&net.Dialer{}, testCert.Certificate[0])
	return pbconnect.NewServicesServiceClient(connect.NewClient(connecthttp.NewTransport(port, "https://"+ln.Addr().String()), interceptors...))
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

// Status answers the services' build, and how much data they keep, which
// they measure as they start: the bytes of the files in their data.
func TestStatusAnswersTheVersionAndDataSize(t *testing.T) {
	cfg := testConfig(t)
	for name, size := range map[string]int{"a": 100, "b/c": 23} {
		path := filepath.Join(cfg.DataDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	client := running(t, cfg, testToken)
	var resp *pb.ServicesStatusResponse
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var err error
		if resp, err = client.Status(t.Context(), &pb.ServicesStatusRequest{}); err != nil {
			t.Fatal(err)
		}
		if resp.DataBytes != nil || time.Now().After(deadline) {
			break
		}
	}
	if resp.GetVersion() != testVersion {
		t.Errorf("Status().Version = %q, want %q", resp.GetVersion(), testVersion)
	}
	if resp.DataBytes == nil || resp.GetDataBytes() != 123 {
		t.Errorf("Status().DataBytes = %v, want 123 within 5 seconds", resp.DataBytes)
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

// Without the port's certificate, the services could not serve the port:
// Run refuses, naming the environment variable; and so it does with one it
// can't read.
func TestRunNeedsThePortsCertificate(t *testing.T) {
	for _, c := range []struct {
		name, tls, says string
	}{
		{"none", "", "HOMESTEAD_SERVICES_TLS is not set"},
		{"unreadable", "-----BEGIN CERTIFICATE-----\n-----END CERTIFICATE-----\n", "HOMESTEAD_SERVICES_TLS: "},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := testConfig(t)
			cfg.TLS = []byte(c.tls)
			if err := Run(t.Context(), "127.0.0.1:0", cfg); err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("Run = %v, want an error saying %q", err, c.says)
			}
		})
	}
}

// The services serve their port over TLS alone: a call with no TLS is
// never answered.
func TestPortServesTLSAlone(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, ln, testConfig(t), testLink(noDaemon{})) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve returned %v once its context ended, want nil", err)
		}
	})
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	plain := &http.Client{Transport: withToken{token: testToken, next: &http.Transport{Protocols: &protocols}}}
	client := pbconnect.NewServicesServiceClient(connect.NewClient(connecthttp.NewTransport(plain, "http://"+ln.Addr().String())))
	if _, err := client.Status(t.Context(), &pb.ServicesStatusRequest{}); err == nil {
		t.Error("Status with no TLS = nil, want an error")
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

// A measure of the services' data stops as its context ends, at the next
// file or folder it comes to, so a stop of the services isn't held by a
// walk of a large volume.
func TestMeasureStopsAsItsContextEnds(t *testing.T) {
	dir := t.TempDir()
	for _, sub := range []string{"a", "b", "c"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, sub, "file"), []byte("12345"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := measure(t.Context(), dir); err != nil || n != 15 {
		t.Fatalf("measure = %d, %v; want 15", n, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if n, err := measure(ctx, dir); !errors.Is(err, context.Canceled) {
		t.Errorf("measure with its context ended = %d, %v; want context.Canceled", n, err)
	}
}
