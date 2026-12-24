package servicesctl

import (
	"context"
	"strconv"
	"strings"
)

// When the services fail, the Services row says to see the daemon's log
// (seeTheLog), and the daemon's log gets the last lines the services wrote,
// with why it copied them: once each time the container is found stopped
// (noteStopped), once each time the services stop answering (noteSilent),
// and once they have stopped to be replaced (ensure). The container keeps
// its log as a workload's is kept, in podman's k8s-file, capped at
// logMaxSize, which podman logs reads.

const (
	// logTail is how many of the services' last log lines the daemon's log
	// gets.
	logTail = 20
	// logMaxSize caps the container's log, as a workload's is capped.
	logMaxSize = "1mb"
)

// noteStopped copies the services' last lines into the daemon's log, as
// the container is found in status, not running, unless they were copied
// since it last ran.
func (s *Supervisor) noteStopped(ctx context.Context, status string) {
	s.mu.Lock()
	logged := s.stopLogged
	s.stopLogged = true
	s.mu.Unlock()
	if !logged {
		s.copyLog(ctx, "stopped", "status", status)
	}
}

// noteRunning notes that the container runs, or was started: the next time
// it is found stopped, its last lines are copied again.
func (s *Supervisor) noteRunning() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopLogged = false
}

// noteSilent copies the services' last lines into the daemon's log, with
// err, why their Status failed, as the Services row says found, unless
// they were copied since the row last said so: once until they answer
// again (noteAnswered), or the row says something else.
func (s *Supervisor) noteSilent(ctx context.Context, found string, err error) {
	s.mu.Lock()
	logged := s.silence == found
	s.silence = found
	s.mu.Unlock()
	if !logged {
		s.copyLog(ctx, "doesn't answer", "found", found, "err", err)
	}
}

// noteAnswered notes that the services answer: the next time they don't,
// their last lines are copied again.
func (s *Supervisor) noteAnswered() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.silence = ""
}

// copyLog copies the services' last logTail lines into the daemon's log,
// at Warn, after a line that says what the container does, with attrs. A
// read of them that fails, or takes longer than logTimeout, is logged at
// Warn in their place. podman logs reads them as every podman call runs:
// on a Mac, in the machine, with the daemon's own TMPDIR.
func (s *Supervisor) copyLog(ctx context.Context, does string, attrs ...any) {
	ctx, cancel := context.WithTimeout(ctx, logTimeout)
	defer cancel()
	out, err := s.podman(ctx, "read the services' log", nil, nil, "logs", "--tail", strconv.Itoa(logTail), containerName)
	if err != nil {
		s.log.Warn("the services container "+does+": reading its last log lines failed", append(attrs, "read_err", err)...)
		return
	}
	s.log.Warn("the services container "+does+": its last log lines follow", attrs...)
	for line := range strings.Lines(string(out)) {
		s.log.Warn("services' log", "line", strings.TrimRight(line, "\r\n"))
	}
}
