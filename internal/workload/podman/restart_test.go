package podman

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/workload"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// diskEngine is the fake engine with log files on the disk, in dir, as the
// engine keeps them. stopping runs while a restart waits for the unit to
// stop.
type diskEngine struct {
	*workloadtest.Engine
	dir      string
	stopping func()
}

func (e *diskEngine) Start(ctx context.Context, name string, restart bool, record *workload.LogRecord) error {
	if restart && e.stopping != nil {
		e.stopping()
	}
	if err := newLogs(e.dir, name, record); err != nil {
		return err
	}
	return e.Engine.Start(ctx, name, restart, record)
}

func (e *diskEngine) LogRecord(name string) (*workload.LogRecord, error) {
	return readLogRecord(e.dir, name)
}

func (e *diskEngine) OpenLog(name string, tail int) (workload.RunLog, error) {
	return openRunLog(e.dir, name, tail)
}

// A container prints on while a restart stops it, for longer than its log
// has room: a follower that looks now and then gives every line, blanked,
// and marks no more than the rollover and the restart, unless the restart
// gives the container another value, which withholds the lines until it is
// done.
func TestFollowThroughARestart(t *testing.T) {
	secret := func(id string) []workload.SecretUse {
		return []workload.SecretUse{{Name: "a/TOKEN", Target: "TOKEN", ValueID: id}}
	}
	for name, test := range map[string]struct {
		before, after []workload.SecretUse
		withheld      bool
	}{
		"no secrets":       {},
		"the same secret":  {before: secret("1"), after: secret("1")},
		"a new value":      {before: secret("1"), after: secret("2"), withheld: true},
		"a secret removed": {before: secret("1"), withheld: true},
	} {
		for _, rolls := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, rolls over %v", name, rolls), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					clk := clock.NewFake(time.Date(2026, 12, 10, 20, 30, 0, 0, time.UTC))
					e := &diskEngine{Engine: workloadtest.New(clk), dir: t.TempDir()}
					values := workloadtest.NewValues()
					values.Set("a/TOKEN", "hunter2", "1")
					r := workload.NewReconciler(e, workloadtest.NewStorage(), values, clk, slog.New(slog.DiscardHandler))
					list := func(description string, secrets []workload.SecretUse) {
						r.SetList([]workload.Spec{{Name: "a", Quadlet: []byte("[Unit]\nDescription=" + description + "\n[Container]\nImage=r.io/a\n"), Secrets: secrets}})
					}
					r.SetChecks(workloadtest.CanRun)
					list("one", test.before)
					ctx, cancel := context.WithCancel(t.Context())
					done := make(chan error, 1)
					go func() { done <- r.Run(ctx) }()
					synctest.Wait()

					f, err := r.Follow("a", -1)
					if err != nil {
						t.Fatal(err)
					}
					defer f.Close()
					var got []string
					poll := func() {
						entries, err := f.Poll(ctx)
						if err != nil {
							t.Fatal(err)
						}
						for _, entry := range entries {
							text := map[workload.LogMark]string{workload.MarkRestarted: "<restarted>", workload.MarkSkipped: "<skipped>", workload.MarkSecretsUnknown: "<secrets unknown>"}[entry.Mark]
							got = append(got, text+entry.Text)
						}
					}
					print := func(text string) { write(t, containerLogPath(e.dir, "a"), k8sLine("stdout", "F", text)) }
					print("up hunter2")
					poll()
					e.stopping = func() {
						for i := range 6 {
							if rolls && i == 3 {
								// The new file's first line may be cut, and is dropped.
								rollOver(t, e.dir, k8sLine("stdout", "F", "cut"))
							}
							print(fmt.Sprintf("stopping %d hunter2", i))
							poll()
						}
					}
					if len(test.after) > 0 && test.after[0].ValueID != "1" {
						values.Set("a/TOKEN", "swordfish", test.after[0].ValueID)
					}
					list("two", test.after)
					synctest.Wait()
					print("up again")
					for range 4 {
						poll()
					}

					value := "••••"
					if test.before == nil {
						value = "hunter2" // no secret of a's
					}
					want := []string{"up " + value}
					if test.withheld {
						want = append(want, "<secrets unknown>")
					}
					for i := range 6 {
						if rolls && i == 3 {
							want = append(want, "<skipped>")
						}
						want = append(want, fmt.Sprintf("stopping %d %s", i, value))
					}
					want = append(want, "<restarted>", "up again")
					if !slices.Equal(got, want) {
						t.Errorf("the follower gave\n%q, want\n%q", got, want)
					}
					cancel()
					if err := <-done; err != nil {
						t.Error(err)
					}
				})
			})
		}
	}
}
