package servicesctl

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/transport"
)

// statusTimeout bounds the Doctor's call to the services.
const statusTimeout = 5 * time.Second

// Check is the Doctor's Services row: whether the services answer, with the
// image of the binary the supervisor imports. A failure says why in a few
// words: the binary missing; why the last Ensure failed, as podman said it,
// or in the supervisor's own words (foundOf); another server on the
// services' port; the services not answering, or answering from another
// image. The daemon's log has the rest. It holds back none of the node's
// containers, which run without the services.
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
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	resp, err := s.client.Status(ctx, &pb.ServicesStatusRequest{})
	switch {
	case errors.Is(err, transport.ErrNotTheServices):
		return failed("port "+port+" taken", seeTheLog)
	case err != nil:
		return failed("not answering", seeTheLog)
	case resp.GetImageTag() != tag:
		return failed("old version", seeTheLog)
	}
	return doctor.Check{Name: doctor.ServicesCheck, OK: true, Found: "running"}
}

// seeTheLog is the fix of a failure of the Services row's: the daemon's log
// says what failed, in full, and when.
const seeTheLog = "see the daemon's log"

// failed is the Services row of a failure: found, with its fix. It holds
// back no container.
func failed(found, fix string) doctor.Check {
	return doctor.Check{Name: doctor.ServicesCheck, Found: found, Fix: fix, Contained: true}
}
