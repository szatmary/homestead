package join

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/replication"
	"github.com/szatmary/homestead/internal/store"
)

// errCloseFailed is the error with which the streams of closeFails close.
var errCloseFailed = errors.New("the stream would not close")

// closeFails is a client interceptor whose streams fail to close, with
// errCloseFailed, once they have closed.
func closeFails(next connect.ClientFunc) connect.ClientFunc {
	return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
		stream, err := next(ctx, spec)
		if err != nil {
			return nil, err
		}
		return failingClose{stream}, nil
	}
}

type failingClose struct{ connect.ClientStream }

func (s failingClose) Close() error { return errors.Join(s.ClientStream.Close(), errCloseFailed) }

// decider is a JoinService whose JoinAwait answers with decision alone.
type decider struct {
	pbconnect.UnimplementedJoinServiceHandler
	decision *pb.JoinAwaitResponse
}

func (d decider) JoinAwait(_ context.Context, _ *pb.JoinAwaitRequest, stream pbconnect.JoinServiceJoinAwaitServerStream) error {
	return stream.Send(d.decision)
}

// A decision that JoinAwait delivered is the outcome of the call, though the
// stream then fails to close: the error is logged at Debug, and changes
// nothing. An APPROVED that was received and checked has saved the node's
// certificates, and a join whose outcome is APPROVED removes nothing.
func TestADecisionOutlastsAStreamThatFailsToClose(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	identity, err := nodefiles.NewIdentity("joiner")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := identity.PublicKeys()
	if err != nil {
		t.Fatal(err)
	}
	caPEM, caKey, err := ca.Create(now)
	if err != nil {
		t.Fatal(err)
	}
	webCAPEM, webCAKey, err := ca.CreateWebCA(now)
	if err != nil {
		t.Fatal(err)
	}
	webCA, err := ca.ParseCACert(webCAPEM)
	if err != nil {
		t.Fatal(err)
	}
	nodeCert, err := ca.SignNode(caPEM, caKey, identity.CertKey.PublicKey(), identity.ID, "node", now)
	if err != nil {
		t.Fatal(err)
	}
	webCert, err := ca.SignWeb(webCAPEM, webCAKey, &identity.WebKey.PublicKey, identity.ID, "node", now)
	if err != nil {
		t.Fatal(err)
	}
	// A leader-eligible node, whose store the approval seeds: a worker's
	// approval would need the certificates of the member that sent it, which
	// this plain HTTP server presents none of.
	own, err := proto.Marshal(recordstest.NodeOf(t, identity, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL))
	if err != nil {
		t.Fatal(err)
	}
	member := replication.ToProto(store.Record{
		Key:   store.Key{Kind: store.KindNode, ID: identity.ID.String()},
		Value: own,
		Stamp: hlc.Stamp{Wall: now.UnixMilli(), Node: identity.ID},
	})

	for name, decision := range map[string]*pb.JoinAwaitResponse{
		"APPROVED": {State: pb.JoinState_JOIN_STATE_APPROVED, NodeCertPem: nodeCert, WebCertPem: webCert, Members: []*pb.Record{member}},
		"REJECTED": {State: pb.JoinState_JOIN_STATE_REJECTED, Reason: "rejected"},
	} {
		t.Run(name, func(t *testing.T) {
			rpc := connect.NewServer()
			pbconnect.RegisterJoinServiceHandler(rpc, decider{decision: decision})
			mux := http.NewServeMux()
			connecthttp.Mount(mux, rpc)
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			// Join saves the identity before the exchange begins.
			dir := t.TempDir()
			if err := nodefiles.SaveIdentity(dir, identity); err != nil {
				t.Fatal(err)
			}
			var logged bytes.Buffer
			j := &joiner{
				cfg: Config{
					Dir:   dir,
					Clock: clock.NewFake(now),
					Log:   slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})),
				},
				id:   identity,
				keys: keys,
			}
			w := &wait{t: &trusted{
				code:     "123456",
				caPEM:    caPEM,
				webCAPEM: webCAPEM,
				webCA:    webCA,
				service:  pbconnect.NewJoinServiceClient(connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL), closeFails)),
			}, confirmed: true, shown: true}

			outcome, err := j.awaitOnce(t.Context(), w)
			if err != nil || outcome.State != decision.GetState() || outcome.Code != "123456" {
				t.Fatalf("awaitOnce = %v, code %q, %v; %v; want %v, with the code, and no error", outcome.State, outcome.Code, outcome.Err, err, decision.GetState())
			}
			switch decision.GetState() {
			case pb.JoinState_JOIN_STATE_APPROVED:
				if outcome.Err != nil {
					t.Errorf("the outcome APPROVED carries %v", outcome.Err)
				}
				if _, err := nodefiles.LoadCerts(j.cfg.Dir); err != nil {
					t.Errorf("the approved node's certificates: %v", err)
				}
			case pb.JoinState_JOIN_STATE_REJECTED:
				if !errors.Is(outcome.Err, ErrRejected) {
					t.Errorf("the outcome REJECTED carries %v, want ErrRejected", outcome.Err)
				}
			}
			if line := logged.String(); !strings.Contains(line, "level=DEBUG") || !strings.Contains(line, errCloseFailed.Error()) {
				t.Errorf("logged %q; want the close error at Debug", line)
			}
		})
	}
}
