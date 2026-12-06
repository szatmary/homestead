package join

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// startRefuser is a JoinService whose JoinStart answers Unavailable, which
// a join works around, by calling again, until its calls number unavailable;
// then PermissionDenied, which ends the join.
type startRefuser struct {
	pbconnect.UnimplementedJoinServiceHandler
	unavailable int32
	calls       *atomic.Int32
}

func (s startRefuser) JoinStart(context.Context, *pb.JoinStartRequest) (*pb.JoinStartResponse, error) {
	if s.calls.Add(1) <= s.unavailable {
		return nil, connect.NewError(connect.CodeUnavailable, "the leader is restarting")
	}
	return nil, connect.NewError(connect.CodePermissionDenied, "this machine may not join")
}

// dialerTo is a Dialer that dials addr, whatever address it is asked for.
type dialerTo string

func (d dialerTo) DialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	var dialer net.Dialer
	return dialer.DialContext(ctx, network, string(d))
}

// Only the last Progress of a join is its Outcome: a problem that Join
// works around, by calling again, is not, and the error that ends the join
// is.
func TestOnlyTheLastProgressIsTheOutcome(t *testing.T) {
	rpc := connect.NewServer()
	pbconnect.RegisterJoinServiceHandler(rpc, startRefuser{unavailable: 2, calls: &atomic.Int32{}})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	fake := clock.NewFake(time.Now())
	progress, err := Join(t.Context(), Config{
		Dir:      t.TempDir(),
		Name:     "joiner",
		Hostname: "joiner",
		Addr:     "member.example:7443",
		Facts:    &pb.Facts{Cores: 2, MemBytes: 2 << 30},
		Dialer:   dialerTo(srv.Listener.Addr().String()),
		Clock:    fake,
		Log:      slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		p, _ := nextProgress(t, progress, fake)
		if connect.CodeOf(p.Err) != connect.CodeUnavailable || p.Outcome {
			t.Fatalf("the join reports %v, outcome %v; want the problem it works around, Unavailable, as no outcome", p.Err, p.Outcome)
		}
	}
	p, open := nextProgress(t, progress, fake)
	if !open || connect.CodeOf(p.Err) != connect.CodePermissionDenied || !p.Outcome {
		t.Fatalf("the join reports %v, outcome %v, the channel open %v; want the error that ended it, PermissionDenied, as its outcome", p.Err, p.Outcome, open)
	}
	if p, open := nextProgress(t, progress, fake); open {
		t.Errorf("the join reports %v after its outcome, want its channel closed", p)
	}
}

// A store left from an earlier cluster, as a wipe that did not finish
// leaves it, refuses a join before it saves an identity, saying how to
// start afresh.
func TestJoinRefusesAStoreLeftFromAnEarlierCluster(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(nodefiles.StorePath(dir), []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Join(t.Context(), Config{
		Dir:      dir,
		Name:     "joiner",
		Hostname: "joiner",
		Addr:     "member.example:7443",
		Facts:    &pb.Facts{Cores: 2, MemBytes: 2 << 30},
		Dialer:   dialerTo("member.example:7443"),
		Clock:    clock.NewFake(time.Now()),
		Log:      slog.New(slog.DiscardHandler),
	})
	if err == nil || !strings.Contains(err.Error(), nodefiles.StorePath(dir)) || !strings.HasSuffix(err.Error(), nodefiles.StartAfresh(dir)) {
		t.Fatalf("Join = %v, want a refusal naming %s, and saying how to start afresh", err, nodefiles.StorePath(dir))
	}
	if _, err := nodefiles.LoadIdentity(dir); !errors.Is(err, nodefiles.ErrNoIdentity) {
		t.Fatalf("the refused join left an identity behind: %v", err)
	}
}

// nextProgress returns the join's next Progress, and whether its channel is
// still open, within a minute. Meanwhile it advances fake by retryInterval
// every 10 ms, so that a join that pauses before it calls again goes on,
// once it has begun to wait.
func nextProgress(t *testing.T, progress <-chan Progress, fake *clock.Fake) (Progress, bool) {
	t.Helper()
	deadline := time.After(time.Minute)
	for {
		select {
		case p, open := <-progress:
			return p, open
		case <-time.After(10 * time.Millisecond):
			fake.Advance(retryInterval)
		case <-deadline:
			t.Fatal("the join reported nothing within a minute")
		}
	}
}
