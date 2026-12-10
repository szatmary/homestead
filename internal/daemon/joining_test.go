package daemon

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/logtest"
)

// A problem that a join works around reaches the join's caller, and the
// daemon's log at Info, saying that the join keeps trying, when it first
// happens, and again whenever it changes: a retry that meets the same
// problem sends, and logs, nothing new. A problem that comes back after the
// join went on without one has changed again. The error that ends the join
// is its outcome, which the call's own error carries: it is no problem the
// join works around, and is logged once, as the join's end.
func TestJoinSendsEachProblemOnceUntilItChanges(t *testing.T) {
	refused := errors.New("join: JoinStart: unavailable: dial tcp 192.0.2.1:7443: connect: connection refused")
	restarting := errors.New("join: waiting for the decision: unavailable: the leader is restarting")
	ended := errors.New("join: JoinStart: permission_denied: this machine may not join")
	pending := pb.JoinState_JOIN_STATE_PENDING
	reports := []join.Progress{
		{Err: refused},
		{Err: refused},
		{State: pending, Code: "123456"},
		{State: pending, Code: "123456", Err: restarting},
		{State: pending, Code: "123456", Err: restarting},
		{State: pending, Code: "123456", Err: refused},
		{State: pending, Code: "123456"},
		{State: pending, Code: "123456", Err: refused},
		{Err: ended, Outcome: true},
	}
	progress := make(chan join.Progress, len(reports))
	for _, p := range reports {
		progress <- p
	}
	close(progress)

	lines := &logtest.Lines{}
	d := &Daemon{cfg: Config{Log: slog.New(lines)}}
	var sent []string
	last, err := d.follow(progress, func(msg *pb.LocalServiceJoinResponse) error {
		switch event := msg.GetEvent().(type) {
		case *pb.LocalServiceJoinResponse_Code:
			sent = append(sent, "code "+event.Code)
		case *pb.LocalServiceJoinResponse_Problem:
			sent = append(sent, "problem "+event.Problem)
		default:
			t.Errorf("follow sent %v, want a code or a problem", msg)
		}
		return nil
	}, func() { t.Error("follow abandoned a join whose caller is there") })
	if err != nil || last.Err != ended {
		t.Fatalf("follow = %v, %v; want the outcome, which ended the join with %v", last.Err, err, ended)
	}
	want := []string{"problem " + refused.Error(), "code 123456", "problem " + restarting.Error(), "problem " + refused.Error(), "problem " + refused.Error()}
	if strings.Join(sent, "\n") != strings.Join(want, "\n") {
		t.Errorf("follow sent\n%s\nwant\n%s", strings.Join(sent, "\n"), strings.Join(want, "\n"))
	}
	var logged []string
	for _, line := range lines.Take() {
		logged = append(logged, line)
		if !strings.HasPrefix(line, "INFO ") {
			t.Errorf("the daemon logged %q, want everything at Info", line)
		}
	}
	wantLogged := []error{refused, restarting, refused, refused, ended}
	if len(logged) != len(wantLogged) {
		t.Fatalf("the daemon logged %q, want each problem sent, once, then the join's end: %d lines", logged, len(wantLogged))
	}
	for i, err := range wantLogged {
		problem := i < len(wantLogged)-1
		if !strings.Contains(logged[i], fmt.Sprint(err)) || strings.Contains(logged[i], "keeps trying") != problem {
			t.Errorf("the daemon's line %d is %q, want it to name %v, and to say that the join keeps trying: %v", i, logged[i], err, problem)
		}
	}
}
