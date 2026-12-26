package workload_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/szatmary/homestead/internal/workload"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// Marks, as wantPoll names them.
const (
	restarted = "<restarted>"
	skipped   = "<skipped>"
	unknown   = "<secrets unknown>"
)

// follow runs list, and follows the container a from its last tail lines.
func (x *harness) follow(tail int, list ...workload.Spec) *workload.Follower {
	x.t.Helper()
	x.r.SetChecks(workloadtest.CanRun)
	x.r.SetList(list)
	x.start()
	f, err := x.r.Follow("a", tail)
	if err != nil {
		x.t.Fatal(err)
	}
	x.t.Cleanup(func() { f.Close() })
	return f
}

// print has container a's app print each of texts, as a line.
func (x *harness) print(texts ...string) {
	for _, text := range texts {
		x.engine.AppendLog("a", workload.LogLine{Time: t0, Text: text})
	}
}

// wantPoll fails the test unless one Poll of f gives want: the text of each
// line, Podman's after "podman: ", and the marks.
func (x *harness) wantPoll(f *workload.Follower, want ...string) {
	x.t.Helper()
	entries, err := f.Poll(x.t.Context())
	if err != nil {
		x.t.Fatalf("Poll: %v", err)
	}
	var got []string
	for _, e := range entries {
		text := map[workload.LogMark]string{workload.MarkRestarted: restarted, workload.MarkSkipped: skipped, workload.MarkSecretsUnknown: unknown}[e.Mark] + e.Text
		if e.Podman {
			text = "podman: " + text
		}
		got = append(got, text)
	}
	if !slices.Equal(got, want) {
		x.t.Errorf("Poll gave %.300q, want %.300q", got, want)
	}
}

func (x *harness) invocation(id string) {
	x.engine.Update("a", func(u *workload.UnitState) { u.InvocationID = id })
}

func TestFollowBlanksThenCuts(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "hunter2-hunter2", "1")
		f := x.follow(10, secretSpec("a", "a/TOKEN", "1"))
		x.print(strings.Repeat("x", 4090)+"hunter2-hunter2"+strings.Repeat("y", 895), "bad \xff byte")
		entries, err := f.Poll(t.Context())
		if err != nil || len(entries) != 2 {
			t.Fatalf("Poll = %d entries, %v; want 2", len(entries), err)
		}
		text := entries[0].Text
		if strings.Contains(text, "h") || len(text) > 4096 || len(text) < 4090 || !utf8.ValidString(text) {
			t.Errorf("the line is %d bytes, ending %q; want at most 4096, with no part of the value", len(text), text[len(text)-20:])
		}
		if want := "bad \uFFFD byte"; entries[1].Text != want {
			t.Errorf("the second line is %q, want %q", entries[1].Text, want)
		}
	})
}

func TestFollowTail(t *testing.T) {
	reconcile(t, func(x *harness) {
		f := x.follow(3, spec("a", 1))
		x.print("one", "two")
		x.engine.AppendLog("a", workload.LogLine{Podman: true, Text: "pulled"}, workload.LogLine{Podman: true, Text: "made"})
		x.wantPoll(f, "podman: made", "one", "two")
		x.wantPoll(f)
		x.print("three")
		x.wantPoll(f, "three")
		x.engine.RollLog("a")
		x.print("four")
		x.wantPoll(f, skipped, "four")
	})
}

// changeSecret gives a's secret the value text, of value ID id, and lists
// it, holding the restart back until the returned func is called.
func (x *harness) changeSecret(text, id string) (restart func()) {
	x.values.Set("a/TOKEN", text, id)
	x.engine.During("Reload", failWith(errors.New("systemd is away")))
	x.r.SetList([]workload.Spec{secretSpec("a", "a/TOKEN", id)})
	x.settle()
	return func() {
		x.engine.During("Reload", nil)
		x.after(workload.PassInterval)
	}
}

func TestFollowSecretChanged(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "hunter2", "1")
		f := x.follow(10, secretSpec("a", "a/TOKEN", "1"))
		x.print("with hunter2")
		x.wantPoll(f, "with ••••")

		restart := x.changeSecret("swordfish", "2")
		if _, _, ok := x.r.LogSecrets("a"); ok {
			t.Error("LogSecrets is ok before the restart")
		}
		late, err := x.r.Follow("a", 10)
		if err != nil {
			t.Fatal(err)
		}
		x.print("still hunter2")
		x.wantPoll(f, unknown)
		x.wantPoll(late, unknown)
		// systemd's own restart gives the old files' process the new value.
		x.invocation(run2)
		x.print("already swordfish")
		x.wantPoll(f)
		x.wantPoll(late)

		restart()
		x.print("now swordfish")
		x.wantPoll(f, "still ••••", "already ••••", restarted, "now ••••")
		x.wantPoll(f)
		x.wantPoll(late, "now ••••")
	})
}

// The old files' lines hold values the follower never had: they are dropped.
func TestFollowDropsARunItNeverHadTheValuesOf(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.SetError(errKVAway)
		f := x.follow(10, secretSpec("a", "a/TOKEN", "1"))
		x.print("with hunter2")
		x.wantPoll(f, unknown)
		x.values.SetError(nil)
		x.changeSecret("swordfish", "2")()
		x.print("now swordfish")
		x.wantPoll(f, restarted, "now ••••")
	})
}

// A new value and its restart come while a Poll reads the old files, whose
// values were never looked up, as they were empty until then: their lines are
// dropped, though the files are closed by the next Poll.
func TestFollowDropsHeldLinesOfAnEndedRun(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "hunter2", "1")
		f := x.follow(10, secretSpec("a", "a/TOKEN", "1"))
		x.wantPoll(f)
		x.print("with hunter2")
		x.duringReplaced(func() { x.changeSecret("swordfish", "2")() })
		x.wantPoll(f, unknown)
		x.print("now swordfish")
		x.wantPoll(f, restarted, "now ••••")
	})
}

// So are lines whose Poll failed before it knew of systemd's own restart,
// which gave the container a value that is gone by the next Poll.
func TestFollowDropsHeldLinesOfAFailedPoll(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "hunter2", "1")
		f := x.follow(10, secretSpec("a", "a/TOKEN", "1"))
		x.print("with hunter2")
		x.wantPoll(f, "with ••••")
		x.values.Set("a/TOKEN", "between", "2")
		x.print("with between")
		x.engine.During("State a", failWith(errors.New("systemd is away")))
		if _, err := f.Poll(t.Context()); err == nil {
			t.Error("Poll worked with no unit state")
		}
		x.engine.During("State a", nil)
		x.changeSecret("swordfish", "3")()
		x.print("now swordfish")
		x.wantPoll(f, restarted, "now ••••")
	})
}

// So are lines printed after a lookup failed with no line held yet, as when
// systemd's own restart gave the container a newer value.
func TestFollowDropsLinesPrintedAfterAFailedLookup(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "hunter2", "1")
		f := x.follow(10, secretSpec("a", "a/TOKEN", "1"))
		x.invocation(run1)
		x.print("with hunter2")
		x.wantPoll(f, "with ••••")
		x.values.Set("a/TOKEN", "between", "2")
		x.invocation(run2)
		x.wantPoll(f, unknown)
		x.print("with between")
		x.changeSecret("swordfish", "3")()
		x.print("now swordfish")
		x.wantPoll(f, restarted, "now ••••")
	})
}

// duringReplaced runs do in the next Replaced of a's logs, before it
// answers.
func (x *harness) duringReplaced(do func()) {
	x.engine.During("Replaced a", func(context.Context) error {
		x.engine.During("Replaced a", nil)
		do()
		return nil
	})
}

// A value that only systemd's own restart gave the container, newer than the
// list's, was replaced before it was looked up: the old files' lines are
// dropped.
func TestFollowDropsLinesOfAValueNeverLookedUp(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "hunter2", "1")
		f := x.follow(10, secretSpec("a", "a/TOKEN", "1"))
		x.invocation(run1)
		x.print("with hunter2")
		x.wantPoll(f, "with ••••")
		x.values.Set("a/TOKEN", "between", "2")
		x.invocation(run2)
		x.print("with between")
		x.wantPoll(f, unknown)
		x.changeSecret("swordfish", "3")()
		x.print("now swordfish")
		x.wantPoll(f, restarted, "now ••••")
	})
}

func TestFollowRestart(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "hunter2", "1")
		f := x.follow(10, secretSpec("a", "a/TOKEN", "1"))
		x.invocation(run1)
		x.print("up")
		x.wantPoll(f, "up")
		x.engine.During("Restart a", func(context.Context) error {
			x.print("bye hunter2")
			return nil
		})
		x.changeSecret("swordfish", "2")()
		x.print("now swordfish")
		x.wantPoll(f, "bye ••••", restarted, "now ••••")
		// The queued restart begins: the mark is given already.
		x.invocation(run2)
		x.wantPoll(f)
	})
}

// systemd's own restart keeps the files, and may give the container a newer
// value than the list knows.
func TestFollowSystemdsRestart(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "hunter2", "1")
		f := x.follow(10, secretSpec("a", "a/TOKEN", "1"))
		x.invocation(run1)
		x.print("one")
		x.wantPoll(f, "one")
		x.invocation(run2)
		x.print("two")
		x.wantPoll(f, "two", restarted)

		x.values.Set("a/TOKEN", "swordfish", "2")
		x.invocation("0000000000000000000000000000cccc")
		x.print("with swordfish")
		x.wantPoll(f, unknown)
	})
}

func TestFollowLookupFails(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.SetError(errKVAway)
		f := x.follow(10, secretSpec("a", "a/TOKEN", "1"))
		x.print("with hunter2")
		x.wantPoll(f, unknown)
		x.wantPoll(f)
		x.values.SetError(nil)
		x.values.Set("a/TOKEN", "hunter2", "1")
		x.wantPoll(f, "with ••••")
		x.values.Asked()
		x.print("again hunter2")
		x.wantPoll(f, "again ••••")
		x.wantAsked() // the values are looked up once for a run
	})
}

// A start with a new value while the logs are being opened leaves them
// unopened: whose they are isn't known. The next Poll opens them. One with the
// same value changes nothing.
func TestFollowOpensLogsDuringAStart(t *testing.T) {
	for name, test := range map[string]struct {
		start func(x *harness)
		polls []string
	}{
		"with a new value": {func(x *harness) {
			x.changeSecret("swordfish", "2")()
			x.print("new swordfish")
		}, []string{unknown, "new ••••"}},
		"with the same value": {func(x *harness) {
			x.stopAndStart()
			x.print("new hunter2")
		}, []string{"new ••••"}},
	} {
		t.Run(name, func(t *testing.T) {
			reconcile(t, func(x *harness) {
				x.values.Set("a/TOKEN", "hunter2", "1")
				f := x.follow(10, secretSpec("a", "a/TOKEN", "1"))
				x.engine.During("OpenLog a", func(context.Context) error {
					x.engine.During("OpenLog a", nil)
					test.start(x)
					return nil
				})
				for _, want := range test.polls {
					x.wantPoll(f, want)
				}
				x.wantPoll(f)
			})
		})
	}
}

// A start between the read of the lines and that of the unit is one mark,
// with the new files.
func TestFollowMarksAStartDuringAPollOnce(t *testing.T) {
	reconcile(t, func(x *harness) {
		f := x.follow(10, spec("a", 1))
		x.invocation(run1)
		x.print("one")
		x.wantPoll(f, "one")
		x.print("two")
		x.engine.During("State a", func(context.Context) error {
			x.engine.During("State a", nil)
			x.r.SetList([]workload.Spec{spec("a", 2)})
			x.settle()
			x.invocation(run2)
			return nil
		})
		x.wantPoll(f, "two")
		x.print("three")
		x.wantPoll(f, restarted, "three")
		x.wantPoll(f)
	})
}

// A container that names no secret again, as when it was started, may have
// been given one by systemd's own restart in between: its lines are withheld
// until Homestead's restart, and then dropped. The next daemon knows it by
// the file, which named the secret.
func TestFollowASecretThatCameAndWent(t *testing.T) {
	for name, back := range map[string]func(x *harness){
		"the same daemon": func(x *harness) { x.r.SetList([]workload.Spec{spec("a", 1)}); x.settle() },
		"the next daemon": func(x *harness) { x.nextDaemon(spec("a", 1)) },
	} {
		t.Run(name, func(t *testing.T) {
			reconcile(t, func(x *harness) {
				f := x.follow(-1, spec("a", 1))
				x.print("one")
				x.wantPoll(f, "one")
				x.changeSecret("hunter2", "1")
				x.invocation(run2) // systemd's own restart, once something reloaded it
				x.print("with hunter2")
				x.wantPoll(f, unknown)
				back(x)
				again, err := x.r.FollowFrom("a", f.Position())
				if err != nil {
					t.Fatal(err)
				}
				x.wantPoll(again, unknown)
				x.engine.During("Reload", nil)
				x.after(workload.PassInterval)
				x.print("two")
				x.wantPoll(again, skipped, restarted, "two")
			})
		})
	}
}

// The doubt outlasts the daemon that wrote both files: the next, which finds
// the file and the record of the logs as the list has them, still gives none
// of the lines, and makes the restart that is owed, once.
func TestFollowASecretThatCameAndWentBeforeThisDaemon(t *testing.T) {
	reconcile(t, func(x *harness) {
		f := x.follow(-1, spec("a", 1))
		x.print("one")
		x.wantPoll(f, "one")
		x.changeSecret("hunter2", "1")
		x.invocation(run2) // systemd's own restart, once something reloaded it
		x.print("with hunter2")
		x.r.SetList([]workload.Spec{spec("a", 1)})
		x.settle()

		x.engine.During("Restart a", failWith(errors.New("systemd is away")))
		x.nextDaemon(spec("a", 1))
		again := x.reopen(f)
		x.wantPoll(again, unknown)
		fresh, err := x.r.Follow("a", 10)
		if err != nil {
			t.Fatal(err)
		}
		x.wantPoll(fresh, unknown)

		x.engine.During("Reload", nil)
		x.engine.During("Restart a", nil)
		x.after(workload.StartLimit)
		x.print("two")
		x.wantPoll(again, skipped, restarted, "two")
		x.wantPoll(fresh, "two")
		x.engine.Take()
		x.after(workload.StartLimit)
		x.nextDaemon(spec("a", 1))
		if calls := x.engine.Take(); slices.Contains(calls, "Restart a") {
			t.Errorf("the calls are %q: the container was restarted again", calls)
		}
	})
}

// A daemon whose first pass changes the file, and no secret, as an update
// may, withholds nothing while it restarts the container.
func TestFollowThroughTheNextDaemonsRestart(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "hunter2", "1")
		f := x.follow(-1, secretSpec("a", "a/TOKEN", "1"))
		x.print("one")
		x.wantPoll(f, "one")
		x.print("two hunter2")
		x.engine.During("Restart a", func(context.Context) error {
			x.engine.During("Restart a", nil)
			x.wantPoll(x.reopen(f), "two ••••")
			return nil
		})
		changed := secretSpec("a", "a/TOKEN", "1")
		changed.Quadlet = append(changed.Quadlet, "Exec=x\n"...)
		x.nextDaemon(changed)
		if calls := x.engine.Take(); !slices.Contains(calls, "Restart a") {
			t.Errorf("the calls are %q, want a restart", calls)
		}
	})
}

// stopAndStart has a's unit end, and the reconciler start it again.
func (x *harness) stopAndStart() {
	x.engine.Update("a", func(u *workload.UnitState) { u.Active = "inactive" })
	x.after(workload.StartLimit)
}

func TestFollowNotHere(t *testing.T) {
	reconcile(t, func(x *harness) {
		f := x.follow(10, spec("a", 1))
		if _, err := x.r.Follow("b", 10); !errors.Is(err, workload.ErrNotHere) {
			t.Errorf("Follow(b) = %v, want ErrNotHere", err)
		}
		x.r.SetList(nil)
		x.settle()
		if _, err := f.Poll(t.Context()); !errors.Is(err, workload.ErrNotHere) {
			t.Errorf("Poll once a left the list = %v, want ErrNotHere", err)
		}
	})
}

// run rises at each start, and ok is false as a file with other secrets is
// written, and as the unit is started with it: a start with the same ones
// leaves it ok.
func TestLogSecrets(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "hunter2", "1")
		notOK := func(context.Context) error {
			if _, _, ok := x.r.LogSecrets("a"); ok {
				t.Error("LogSecrets is ok during the call")
			}
			return nil
		}
		for _, call := range []string{"Write a", "Restart a"} {
			x.engine.During(call, notOK)
		}
		x.follow(10, secretSpec("a", "a/TOKEN", "1"))
		uses, first, ok := x.r.LogSecrets("a")
		if !ok || len(uses) != 1 || uses[0].ValueID != "1" {
			t.Errorf("LogSecrets = %+v, %d, %v; want value 1's, ok", uses, first, ok)
		}
		x.r.SetList([]workload.Spec{secretSpec("a", "a/TOKEN", "2")})
		x.settle()
		uses, second, ok := x.r.LogSecrets("a")
		if !ok || len(uses) != 1 || uses[0].ValueID != "2" || second <= first {
			t.Errorf("LogSecrets = %+v, %d, %v; want value 2's, a run past %d, ok", uses, second, ok, first)
		}

		x.engine.During("Write a", nil) // an unchanged file's write leaves it ok
		x.engine.During("Start a", func(context.Context) error {
			if _, _, ok := x.r.LogSecrets("a"); !ok {
				t.Error("LogSecrets isn't ok during a start with the same value")
			}
			return nil
		})
		x.stopAndStart()
		if _, third, ok := x.r.LogSecrets("a"); !ok || third <= second {
			t.Errorf("LogSecrets after a start = %d, %v; want a run past %d, ok", third, ok, second)
		}

		// The list goes back to value 2 as the file with value 3 is written.
		x.engine.During("Write a", func(ctx context.Context) error {
			x.engine.During("Write a", nil)
			x.r.SetList([]workload.Spec{secretSpec("a", "a/TOKEN", "2")})
			return notOK(ctx)
		})
		x.r.SetList([]workload.Spec{secretSpec("a", "a/TOKEN", "3")})
		x.settle()
	})
}

// reopen returns a Follower of a that goes on from where f is, as another
// daemon does after this one.
func (x *harness) reopen(f *workload.Follower) *workload.Follower {
	x.t.Helper()
	again, err := x.r.FollowFrom("a", f.Position())
	if err != nil {
		x.t.Fatal(err)
	}
	x.t.Cleanup(func() { again.Close() })
	return again
}

func TestFollowFromAPosition(t *testing.T) {
	reconcile(t, func(x *harness) {
		f := x.follow(-1, spec("a", 1))
		x.print("one", "two")
		x.wantPoll(x.reopen(f), "one", "two") // f has given none yet
		x.wantPoll(f, "one", "two")
		x.print("three")
		x.wantPoll(x.reopen(f), "three")
		x.engine.RollLog("a")
		x.print("four")
		rolled := x.reopen(f)
		x.wantPoll(rolled, skipped, "four")
		x.wantPoll(x.reopen(rolled))

		x.r.SetList([]workload.Spec{spec("a", 2)}) // a start gives it new files
		x.settle()
		x.print("five")
		x.wantPoll(x.reopen(rolled), skipped, restarted, "five")
	})
}

// Lines withheld aren't passed over: the position stays before them.
func TestFollowPositionBeforeWithheldLines(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "hunter2", "1")
		f := x.follow(-1, secretSpec("a", "a/TOKEN", "1"))
		x.print("one")
		x.wantPoll(f, "one")
		x.values.SetError(errKVAway)
		x.invocation(run2) // which calls for a new lookup
		x.print("with hunter2")
		x.wantPoll(f, unknown)
		again := x.reopen(f)
		x.values.SetError(nil)
		x.wantPoll(again, "with ••••")
	})
}

func TestFollowLimit(t *testing.T) {
	reconcile(t, func(x *harness) {
		f := x.follow(-1, spec("a", 1))
		f.Limit = workload.LogLimit{Lines: 2, Bytes: 1 << 20}
		x.print("one", "two", "three")
		x.wantPoll(f, "one", "two")
		x.wantPoll(f, "three")
		x.wantPoll(f)
	})
}

// nextDaemon ends the daemon, as in the middle of a call, and has another
// run list on the same machine.
func (x *harness) nextDaemon(list ...workload.Spec) {
	x.t.Helper()
	x.cancel()
	if err := <-x.done; err != nil {
		x.t.Fatal(err)
	}
	x.r = workload.NewReconciler(x.engine, x.storage, x.values, x.clock, slog.New(x.lines))
	x.r.SetChecks(workloadtest.CanRun)
	x.r.SetList(list)
	x.start()
}

func untilStopped(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// A daemon that stops between the write of a new value's file and the restart
// leaves the old value in the logs, which the next one can't look up: it
// gives none of them, and makes the restart.
func TestFollowAfterADaemonThatOwedARestart(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "hunter2", "1")
		f := x.follow(-1, secretSpec("a", "a/TOKEN", "1"))
		x.print("one")
		x.wantPoll(f, "one")
		x.print("with hunter2")
		x.values.Set("a/TOKEN", "swordfish", "2")
		x.engine.During("Restart a", untilStopped)
		x.r.SetList([]workload.Spec{secretSpec("a", "a/TOKEN", "2")})
		x.settle()

		x.engine.During("Restart a", failWith(errors.New("systemd is away")))
		x.nextDaemon(secretSpec("a", "a/TOKEN", "2"))
		again := x.reopen(f)
		x.wantPoll(again, unknown)
		fresh, err := x.r.Follow("a", 10)
		if err != nil {
			t.Fatal(err)
		}
		x.wantPoll(fresh, unknown)

		x.engine.During("Restart a", nil)
		x.after(workload.StartLimit)
		x.print("now swordfish")
		x.wantPoll(again, skipped, restarted, "now ••••")
		x.wantPoll(fresh, "now ••••")
	})
}

// A restart fails, systemd's own gives the container the new value in the old
// files, and the value changes again: the one between is never looked up, so
// the rest of the old files is dropped.
func TestFollowDropsAValueBetweenTwoChanges(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "hunter2", "1")
		f := x.follow(10, secretSpec("a", "a/TOKEN", "1"))
		x.print("with hunter2")
		x.wantPoll(f, "with ••••")
		x.changeSecret("between", "2")
		x.invocation(run2)
		x.print("with between")
		x.wantPoll(f, unknown)
		x.changeSecret("swordfish", "3")()
		x.print("now swordfish")
		x.wantPoll(f, restarted, "now ••••")
	})
}

// created is s, created sec seconds after t0.
func created(s workload.Spec, sec int) workload.Spec {
	s.Created = t0.Add(time.Duration(sec) * time.Second)
	return s
}

// A container made again under the name, with the same file, is started
// again, and none of the earlier one's lines are taken for its own, neither
// before that nor after.
func TestFollowAContainerMadeAgain(t *testing.T) {
	reconcile(t, func(x *harness) {
		old := x.follow(-1, created(spec("a", 1), 1))
		x.print("one")
		x.wantPoll(old, "one")
		x.print("two")
		var again *workload.Follower
		// Before the pass has written anything.
		x.engine.During("Installed", func(context.Context) error {
			x.engine.During("Installed", nil)
			f, err := x.r.FollowFrom("a", "")
			if err != nil {
				t.Fatal(err)
			}
			again = f
			x.wantPoll(again, unknown)
			x.wantPoll(old, unknown)
			return nil
		})
		// And before the restart.
		x.engine.During("Restart a", func(context.Context) error {
			x.wantPoll(again)
			return nil
		})
		x.r.SetList([]workload.Spec{created(spec("a", 1), 2)})
		x.settle()
		x.print("three")
		x.wantPoll(again, "three")
		x.wantPoll(old, restarted, "three")
	})
}

// Going back to a list as no pass has seen another leaves the follower where
// it is.
func TestFollowAListTakenBack(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "hunter2", "1")
		f := x.follow(10, secretSpec("a", "a/TOKEN", "1"))
		x.print("one")
		x.wantPoll(f, "one")
		// Both come while a pass runs, which has its list already.
		x.engine.During("Installed", func(context.Context) error {
			x.engine.During("Installed", nil)
			x.r.SetList([]workload.Spec{spec("a", 1)})
			x.r.SetList([]workload.Spec{secretSpec("a", "a/TOKEN", "1")})
			return nil
		})
		x.after(workload.PassInterval)
		x.print("two hunter2")
		x.wantPoll(f, "two ••••")
	})
}

// Logs with no record, as a daemon that kept none left them, are given only
// for a container with no secrets, until its next start; those whose record
// can't be read, for none.
func TestFollowLogsWithNoRecord(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "hunter2", "1")
		x.follow(10, secretSpec("a", "a/TOKEN", "1"))
		x.print("with an earlier value")
		x.engine.DropLogRecord("a")
		x.engine.Take()
		x.nextDaemon(secretSpec("a", "a/TOKEN", "1"))
		f, err := x.r.Follow("a", 10)
		if err != nil {
			t.Fatal(err)
		}
		x.wantPoll(f, unknown)
		if calls := x.engine.Take(); slices.Contains(calls, "Restart a") {
			t.Errorf("the calls are %q: a running container was restarted", calls)
		}
		x.stopAndStart()
		x.print("now hunter2")
		x.wantPoll(f, "now ••••")
	})
	reconcile(t, func(x *harness) {
		x.follow(10, spec("a", 1))
		x.print("one")
		x.engine.DropLogRecord("a")
		x.nextDaemon(spec("a", 1))
		f, err := x.r.Follow("a", 10)
		if err != nil {
			t.Fatal(err)
		}
		x.wantPoll(f, "one")

		x.engine.SetLogRecordError(errors.New("the disk is away"))
		x.nextDaemon(spec("a", 1))
		if f, err = x.r.Follow("a", 10); err != nil {
			t.Fatal(err)
		}
		x.wantPoll(f, unknown)
		if text := strings.Join(x.lines.Take(), "\n"); !strings.Contains(text, "the disk is away") {
			t.Errorf("the log says %q, want why the record can't be read", text)
		}
		x.engine.SetLogRecordError(nil)
		x.after(workload.PassInterval)
		x.wantPoll(f, "one")
	})
}

// A run that failed before its values were known shows none of its log.
func TestFailedRunOfUnknownValues(t *testing.T) {
	reconcile(t, func(x *harness) {
		x.values.Set("a/TOKEN", "hunter2", "1")
		x.engine.SetFailedRun("a", []string{"with an earlier value"})
		x.engine.SetStartsTo("a", "failed")
		x.follow(10, secretSpec("a", "a/TOKEN", "1"))
		x.engine.SetLogRecordError(errors.New("the disk is away"))
		x.engine.Update("a", func(u *workload.UnitState) { u.InvocationID = run2 })
		x.after(workload.PassInterval)
		for _, s := range x.r.Statuses() {
			if strings.Contains(s.Detail, "earlier value") {
				t.Errorf("the status says %q", s.Detail)
			}
		}
	})
}

// A unit between two invocations, or stopped, has none: systemd's restart
// is one mark, and a stop is none.
func TestFollowNoInvocationBetweenTwo(t *testing.T) {
	reconcile(t, func(x *harness) {
		f := x.follow(10, spec("a", 1))
		x.invocation(run1)
		x.print("one")
		x.wantPoll(f, "one")
		x.invocation("")
		x.print("stopping")
		x.wantPoll(f, "stopping")
		x.invocation(run2)
		x.print("two")
		x.wantPoll(f, "two", restarted)
		x.invocation("00000000000000000000000000000000")
		x.print("stopped")
		x.wantPoll(f, "stopped")
		x.wantPoll(f)
	})
}
