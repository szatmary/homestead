package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/szatmary/homestead/internal/discovery/discoverytest"
)

// workAt is the address the tests' work on the local network runs at.
var workAt = net.IPv4(192, 0, 2, 1)

// A run of work on the local network whose context ends, as the node's does
// when it stops or its role changes, is no failure, whatever its work
// returns then. The channel a task waits on for a failure (failure) stays
// open: the task, whose own context ends too, cannot take the end for one,
// whichever of the two its select picks.
func TestLANRunEndedByItsContextIsNoFailure(t *testing.T) {
	for name, returns := range map[string]func(ctx context.Context) error{
		"nil":                 func(context.Context) error { return nil },
		"its context's error": func(ctx context.Context) error { return ctx.Err() },
	} {
		t.Run("work that returns "+name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				r := startLANRun(ctx, "the work", workAt, func(ctx context.Context, _ net.IP) error {
					<-ctx.Done()
					return returns(ctx)
				})
				cancel()
				synctest.Wait() // the work has returned
				select {
				case <-r.failure():
					t.Errorf("the run's failure channel is ready once its context ended, with the error %v: a task would take the end for a failure", r.err)
				default:
				}
				r.stop()
			})
		})
	}
}

// The task's side of the same: a lanWork whose context ends gives its task
// no failure to take (failure), so the task never logs one, which with a nil
// error would panic (failureLog.failed).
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

// Work that returns while its context is live has stopped on its own: a
// failure, with the work's error, or one that says so if it returned none.
func TestLANRunThatStopsOnItsOwnFails(t *testing.T) {
	for _, tc := range []struct {
		name    string
		returns error
		want    string
	}{
		{"with an error", errors.New("the browse broke"), "the browse broke"},
		{"with none", nil, "daemon: the work at 192.0.2.1 stopped on its own"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := startLANRun(t.Context(), "the work", workAt, func(context.Context, net.IP) error { return tc.returns })
				synctest.Wait()
				select {
				case <-r.failure():
					if r.err == nil || !strings.Contains(r.err.Error(), tc.want) {
						t.Errorf("the run failed with %v, want an error that says %q", r.err, tc.want)
					}
				default:
					t.Error("the run's failure channel is not ready once its work stopped on its own")
				}
				r.stop()
			})
		})
	}
}
