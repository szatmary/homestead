package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// The signals a caller can send the helper without root's rights, as
// SIGINT and SIGTSTP from a terminal, are dropped, and the helper goes on;
// a command it runs starts with each signal's own handling, none ignored.
func TestDropCallerSignals(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0])
	cmd.Env = append(os.Environ(), inheritedMode+"=signals")
	out, err := cmd.CombinedOutput()
	if want := "ignored: []\nalive\n"; err != nil || string(out) != want {
		t.Errorf("the child: %v, printed %q; want %q", err, out, want)
	}
}

// A caller that closes the pipe the helper's output goes to doesn't end
// it: the write fails, which the run's error says, and the run goes on to
// its end.
func TestOutputToAClosedPipe(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	read.Close()
	defer write.Close()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), inheritedMode+"=pipe")
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = write, &stderr
	if err := cmd.Run(); err != nil || !strings.HasPrefix(stderr.String(), "went on: write its output: ") || !strings.Contains(stderr.String(), "broken pipe") {
		t.Errorf("the child: %v, said %q; want it to go on, saying its output's write failed on a broken pipe", err, stderr.String())
	}
}
