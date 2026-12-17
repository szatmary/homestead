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
)

// statusTimeout bounds the Doctor's call to the services.
const statusTimeout = 5 * time.Second

// Check is the Doctor's Services row: whether the services answer, with the
// image of the binary the supervisor imports. A failure says why in a few
// words: the binary missing, why the last Ensure failed, as Podman said
// it, or the services not answering, or answering from another image. It
// holds back none of the node's containers, which run without the services.
func (s *Supervisor) Check(ctx context.Context) doctor.Check {
	if _, err := os.Stat(s.binary); errors.Is(err, fs.ErrNotExist) {
		return failed(filepath.Base(s.binary)+" missing", "reinstall Homestead")
	}
	tag, err := s.imageTag()
	if err != nil {
		return failed(err.Error(), "see the daemon's log")
	}
	s.mu.Lock()
	failure := s.failure
	s.mu.Unlock()
	if failure != "" {
		return failed(failure, "see the daemon's log")
	}
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	resp, err := s.client.Status(ctx, &pb.ServicesStatusRequest{})
	switch {
	case err != nil:
		return failed("not answering", "see podman logs "+containerName)
	case resp.GetImageTag() != tag:
		return failed("old version", "see the daemon's log")
	}
	return doctor.Check{Name: checkName, OK: true, Found: "running"}
}

// checkName is the name of the Services row.
const checkName = "Services"

// failed is the Services row of a failure: found, with its fix. It holds
// back no container.
func failed(found, fix string) doctor.Check {
	return doctor.Check{Name: checkName, Found: found, Fix: fix, Contained: true}
}
