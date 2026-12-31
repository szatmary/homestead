package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// shortenLimit sets limit to d for the test.
func shortenLimit(t *testing.T, d time.Duration) {
	t.Helper()
	old := limit
	limit = d
	t.Cleanup(func() { limit = old })
}

// A command that runs past the limit is killed with its whole process
// group, a child it started too; the run ends at once with errTooLong,
// whose line is the helper's last, and nothing written after it shows.
func TestRunnerStopsAtTheLimit(t *testing.T) {
	shortenLimit(t, 200*time.Millisecond)
	pidFile := filepath.Join(t.TempDir(), "child")
	var out bytes.Buffer
	r := &runner{}
	w := r.writer(&out)
	stopped := r.within(func() error {
		err := r.command(t.Context(), []string{"sh", "-c", "sleep 60 & echo $! > " + pidFile + "; echo started; wait"}, w)
		w.Write([]byte("after the limit\n"))
		return err
	})
	if !errors.Is(stopped, errTooLong) {
		t.Fatalf("within = %v, want errTooLong", stopped)
	}
	text, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(string(text)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for unix.Kill(child, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("the command's child %d still runs", child)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := r.command(t.Context(), []string{"true"}, w); !errors.Is(err, errTooLong) {
		t.Errorf("a command after the limit = %v, want errTooLong, and not run", err)
	}
	var last bytes.Buffer
	if code := finish(stopped, &last); code != 1 || last.String() != "homestead-fix: took longer than 10 minutes\n" {
		t.Errorf("finish = %d, printing %q; want 1, printing that it took longer than 10 minutes", code, last.String())
	}
	if out.String() != "started\n" {
		t.Errorf("the output is %q, want only what came before the limit", out.String())
	}
}

// blockedWriter is output whose reader has stopped reading: each write
// waits until the test ends.
type blockedWriter struct{ done <-chan struct{} }

func (b blockedWriter) Write(p []byte) (int, error) {
	<-b.done
	return 0, errors.New("the test ended")
}

// Output that blocks forever doesn't hold the limit up: the command that
// runs past it is killed all the same, with its child, the run ends with
// errTooLong, and the helper's last words wait no longer than lastWait
// for the write that blocks.
func TestRunnerStopsAtTheLimitWhileOutputBlocks(t *testing.T) {
	shortenLimit(t, 200*time.Millisecond)
	old := lastWait
	lastWait = 100 * time.Millisecond
	t.Cleanup(func() { lastWait = old })
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	pidFile := filepath.Join(t.TempDir(), "child")
	r := &runner{}
	w := r.writer(blockedWriter{done})
	stopped := make(chan error, 1)
	go func() {
		stopped <- r.within(func() error {
			return r.command(t.Context(), []string{"sh", "-c", "sleep 60 & echo $! > " + pidFile + "; echo started; wait"}, w)
		})
	}()
	var err error
	select {
	case err = <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the run didn't end at the limit while its output blocked")
	}
	if !errors.Is(err, errTooLong) {
		t.Fatalf("within = %v, want errTooLong", err)
	}
	text, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(string(text)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for unix.Kill(child, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("the command's child %d still runs", child)
		}
		time.Sleep(10 * time.Millisecond)
	}
	code := make(chan int, 1)
	go func() { code <- r.finish(errTooLong, blockedWriter{done}) }()
	select {
	case c := <-code:
		if c != 1 {
			t.Errorf("finish = %d, want 1", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the helper's last words waited on output that blocks")
	}
}

// A fix that ends within the limit ends the run with its own error, and
// its output is all there.
func TestRunnerWithinTheLimit(t *testing.T) {
	shortenLimit(t, time.Minute)
	var out bytes.Buffer
	r := &runner{}
	w := r.writer(&out)
	failed := errors.New("apt-get update failed: exit status 100")
	err := r.within(func() error {
		if err := r.command(t.Context(), []string{"sh", "-c", "echo ran"}, w); err != nil {
			return err
		}
		return failed
	})
	if err != failed || out.String() != "ran\n" {
		t.Errorf("within = %v, output %q; want the fix's error, and %q", err, out.String(), "ran\n")
	}
}

// An install that begins late, by renew, gets the whole limit, counted from
// then, and is ended after it all the same. Once a run has ended, no install
// begins.
func TestRunnerRenew(t *testing.T) {
	shortenLimit(t, 400*time.Millisecond)
	r := &runner{}
	begun := time.Now()
	err := r.within(func() error {
		time.Sleep(300 * time.Millisecond)
		if err := r.renew(); err != nil {
			return err
		}
		return r.command(t.Context(), []string{"sleep", "0.3"}, &bytes.Buffer{})
	})
	if err != nil || time.Since(begun) < 600*time.Millisecond {
		t.Errorf("an install begun late, within its own limit = %v, after %v", err, time.Since(begun))
	}
	begun = time.Now()
	r = &runner{}
	err = r.within(func() error {
		time.Sleep(200 * time.Millisecond)
		return errors.Join(r.renew(), r.command(t.Context(), []string{"sleep", "60"}, &bytes.Buffer{}))
	})
	if !errors.Is(err, errTooLong) || time.Since(begun) < 600*time.Millisecond {
		t.Errorf("an install past its own limit = %v, after %v", err, time.Since(begun))
	}
	if err := r.renew(); !errors.Is(err, errTooLong) {
		t.Errorf("renew once the run has ended = %v, want errTooLong", err)
	}
}
