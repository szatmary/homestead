package servicesctl

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/bytesize"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/transport"
)

const (
	// statusTimeout bounds the Doctor's call to the services.
	statusTimeout = 5 * time.Second
	// logTimeout bounds the read of the services' last log lines
	// (copyLog), which the Doctor's check makes as the services stop
	// answering: a podman that hangs, as on a lock, or on a Mac's machine
	// whose API doesn't answer, holds the Doctor no longer.
	logTimeout = 10 * time.Second
)

// Check is the Doctor's Services row: whether the services answer, with the
// image of the binary the supervisor imports, and if so, their build and
// how much data they keep (runningWords). A failure says why in a few
// words: the binary missing; why the last Ensure failed, as podman said it,
// or in the supervisor's own words (foundOf); another server on the
// services' port; the services not answering, or answering from another
// image. The daemon's log has the rest: a failure of Status puts there why,
// and the services' last lines (noteSilent), read within logTimeout. It
// holds back none of the node's containers, which run without the
// services.
func (s *Supervisor) Check(ctx context.Context) doctor.Check {
	if _, err := os.Stat(s.binary); errors.Is(err, fs.ErrNotExist) {
		return failed(filepath.Base(s.binary)+" missing", "reinstall Homestead")
	}
	s.mu.Lock()
	failure := s.failure
	s.mu.Unlock()
	if failure != nil {
		return failed(foundOf(failure), seeTheLog)
	}
	tag, err := s.imageTag()
	if err != nil {
		return failed(foundOf(err), seeTheLog)
	}
	resp, err := s.status(ctx)
	if err != nil {
		found := "not answering"
		if errors.Is(err, transport.ErrNotTheServices) {
			found = "port " + s.publishedPort() + " taken"
		}
		s.noteSilent(ctx, found, err)
		return failed(found, seeTheLog)
	}
	s.noteAnswered()
	if resp.GetImageTag() != tag {
		return failed("old version", seeTheLog)
	}
	return doctor.Check{Name: doctor.ServicesCheck, OK: true, Found: runningWords(resp)}
}

// status asks the services their Status, within statusTimeout.
func (s *Supervisor) status(ctx context.Context) (*pb.ServicesStatusResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	return s.client.Status(ctx, &pb.ServicesStatusRequest{})
}

// runningWords says in a few words that the services run, as their Status
// answers: their build, as the page shows a node's, and how much data they
// keep, or that it is unknown, before their first measure.
func runningWords(resp *pb.ServicesStatusResponse) string {
	size := "size unknown"
	if resp.DataBytes != nil {
		size = bytesize.Words(resp.GetDataBytes()) + " data"
	}
	return "running " + versionWords(resp.GetVersion()) + ", " + size
}

// pseudoVersion is a pseudo-version that Go records for an untagged build:
// the commit's first 12 characters follow its 14-digit time, and +dirty
// marks changes not committed.
var pseudoVersion = regexp.MustCompile(`[-.]\d{14}-([0-9a-f]{12})(\+dirty)?$`)

// versionWords is a build's version as the page shows a node's (version in
// web/src/lib/format.ts): a pseudo-version as the commit's first 7
// characters, keeping +dirty; any other as it is.
func versionWords(v string) string {
	m := pseudoVersion.FindStringSubmatch(v)
	if m == nil {
		return v
	}
	return m[1][:7] + m[2]
}

// seeTheLog is the fix of a failure of the Services row's: the daemon's log
// says what failed, in full, and when.
const seeTheLog = "see the daemon's log"

// failed is the Services row of a failure: found, with its fix. It holds
// back no container.
func failed(found, fix string) doctor.Check {
	return doctor.Check{Name: doctor.ServicesCheck, Found: found, Fix: fix, Contained: true}
}
