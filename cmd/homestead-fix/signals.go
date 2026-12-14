package main

import (
	"os"
	"os/signal"
	"syscall"
)

// callerSignals are the signals the helper's caller can have sent to it,
// without root's rights: SIGPIPE, by closing the pipe the helper writes
// its output to; and, from a terminal whose foreground process group the
// helper is in, as when it gave the terminal up rather than leave its
// session (leaveSession), SIGINT, SIGQUIT, SIGHUP, SIGTSTP, SIGTTIN and
// SIGTTOU. Any of them could end or stop the helper, and leave the command
// it runs past the limit (limit.go).
var callerSignals = []os.Signal{
	syscall.SIGPIPE, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGHUP,
	syscall.SIGTSTP, syscall.SIGTTIN, syscall.SIGTTOU,
}

// dropCallerSignals catches callerSignals, and drops each as it comes:
// caught, not ignored, so the commands the helper runs start with each
// signal's own handling. A write to a closed pipe then fails with EPIPE,
// which the run notes (lockedWriter), and the helper goes on.
func dropCallerSignals() {
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, callerSignals...)
	go func() {
		for range caught {
		}
	}()
}
