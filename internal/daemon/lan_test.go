package daemon

import (
	"context"
	"log/slog"
	"net"
	"testing"
	"testing/synctest"

	"github.com/szatmary/homestead/internal/discovery/discoverytest"
)

// A lanWork whose context ends gives its task no failure to take (failure),
// so the task never logs one, which with a nil error would panic
// (failureLog.failed). The run beneath it is a workRun, whose own test says
// the same of it (TestWorkRunEndedByItsContextIsNoStopOfItsOwn).
func TestLANWorkEndedByItsContextIsNoFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &lanWork{
			what:      "the work",
			discovery: &discoverytest.LAN{},
			work: func(ctx context.Context, _ net.IP) error {
				<-ctx.Done()
				return nil
			},
			failures: newFailureLog[struct{}](slog.New(slog.DiscardHandler), slog.LevelWarn, ""),
		}
		ctx, cancel := context.WithCancel(t.Context())
		w.look(ctx)
		cancel()
		synctest.Wait() // the work has returned
		select {
		case <-w.failure():
			t.Errorf("the work's failure channel is ready once its context ended, with the error %v: findPeers would take the end for a failure", w.run.err)
		default:
		}
		w.stop()
	})
}
