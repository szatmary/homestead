package cli

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/printable"
)

// followPause is how long followImage waits between two Watches: enough for a
// node to hear of a change that the leader stored.
const followPause = 3 * time.Second

// followImage returns once the container called name runs image, which a change
// that began has it do; or with an error, once it is known that it won't. A
// Watch may end, or have no answer, at any time, as when another node leads:
// the next begins with how things stand.
func (c *invocation) followImage(r *remoteCluster, name, image string) error {
	f := imageFollower{name: name, image: image}
	for said := false; ; c.env.Sleep(followPause) {
		ended, err := r.watchImage(&f)
		switch {
		case ended:
			return err
		case err != nil && !unanswered(err):
			return fmt.Errorf("how it ended isn't known: %w", r.fail(err))
		case err != nil && !said:
			fmt.Fprintln(c.out, "No answer from the cluster: trying again")
			said = true
		}
	}
}

// unanswered reports whether err, from a call to the cluster, may be gone the
// next time: no answer came, or Unavailable, which a node says while no leader
// is known, or that the leader's answer took too long. A server that isn't of
// the cluster stays so.
func unanswered(err error) bool {
	if a, ok := answer(err); ok {
		return a.Code() == connect.CodeUnavailable || a.Code() == connect.CodeDeadlineExceeded
	}
	return !errors.As(err, new(x509.UnknownAuthorityError))
}

// watchImage has f look at each view of one Watch, until it knows how the
// change ended: ended is then true, and err f's. Otherwise err is the Watch's;
// nil if it just ended, or if f has to look again later.
func (r *remoteCluster) watchImage(f *imageFollower) (ended bool, err error) {
	stream, err := r.workloads.Watch(context.Background(), &pb.WorkloadsServiceWatchRequest{})
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, stream.Close()) }()
	for {
		m, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		switch f.look(workloadIn(m.GetView(), f.name)) {
		case followEnded:
			return true, f.failure
		case followUnclear:
			return false, nil
		}
	}
}

// imageFollower tells from the views of a container how a change of its image
// ends. The node that answers may not have heard of the change yet, and show
// how the container was before it, with the failure of the last one: such a
// view counts once one showed this change under way, or a later look says so
// again.
type imageFollower struct {
	name, image string // the container's, and the one it changes to
	heard       bool   // the views count from now on
	failure     error  // why the image didn't change, once it is known
}

// followed is what an imageFollower makes of a view.
type followed int

const (
	followUnderWay followed = iota
	followUnclear           // look again, with a new Watch
	followEnded
)

// look takes a view of the container; nil if there is none of its name.
func (f *imageFollower) look(w *pb.Workload) followed {
	change := w.GetImageChange()
	switch {
	case w == nil:
		f.failure = fmt.Errorf("%s was removed", f.name)
		return followEnded
	case w.GetRunningImage() == f.image:
		return followEnded
	case change.GetState() == pb.ImageChange_STATE_DOWNLOADING:
		f.heard = true
		return followUnderWay
	case !f.heard:
		f.heard = true
		return followUnclear
	}
	why := "it was changed again meanwhile"
	if change != nil {
		why = printable.Line(change.GetError())
	}
	f.failure = fmt.Errorf("%s didn't change: %s", f.name, why)
	return followEnded
}
