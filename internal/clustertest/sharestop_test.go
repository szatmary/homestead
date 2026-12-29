package clustertest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/transport"
)

// createCall is an exclusive CREATE of the file name.
func createCall(name string) *pb.FileCallRequest {
	return &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: name, Flags: &pb.FileOpenFlags{Write: true, Exclusive: true}, Mode: 0o644}
}

// stopNotice is what an AwaitStop answered.
type stopNotice struct {
	*pb.ShareServiceAwaitStopResponse
	err error
}

// awaitStop asks the session's server for its notice as it stops, as the
// storage-client does.
func (s *shareSession) awaitStop() <-chan stopNotice {
	got := make(chan stopNotice, 1)
	go func() {
		resp, err := s.share.AwaitStop(transport.WithPeer(s.t.Context(), s.node), &pb.ShareServiceAwaitStopRequest{ShareId: s.id, Session: s.session})
		got <- stopNotice{resp, err}
	}()
	return got
}

// The services of a Cluster folder's copy in charge stop while a session
// writes in it: their notice comes through their node's daemon, with the
// answer the writer hasn't said it has, and the first call refused, which
// isn't in it, didn't run.
func TestStoppingServicesSayWhichCallsRan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, leader, hub, _, worker := clusterCharge(t)
		s := c.openClusterFolders(t, worker, leader, "db", "/data")
		notice := s.awaitStop()
		type refusal struct {
			number uint64
			err    error
		}
		wrote, refused := make(chan struct{}), make(chan refusal, 1)
		go func() {
			for n := uint64(1); ; n++ {
				_, err := s.share.Call(transport.WithPeer(t.Context(), s.node), &pb.ShareServiceCallRequest{
					ShareId: s.id, Session: s.session, Call: createCall(fmt.Sprintf("file%d", n)), Number: n,
				})
				if err != nil {
					refused <- refusal{n, err}
					return
				}
				if n == 3 {
					close(wrote)
				}
			}
		}()
		<-wrote
		if err := hub.services.breakDown(); err != nil {
			t.Fatal(err)
		}
		first, got := <-refused, <-notice
		if !storage.IsCallNotSent(first.err) {
			t.Errorf("call %d, as the services stop, = %v, want it refused as not run", first.number, first.err)
		}
		if got.err != nil {
			t.Fatalf("AwaitStop = %v, want the services' notice", got.err)
		}
		if len(got.GetRunning()) != 0 {
			t.Errorf("the notice says %v still run, want none", got.GetRunning())
		}
		if a := got.GetAnswers(); len(a) != 1 || a[0].GetNumber() != first.number-1 || a[0].GetResult().GetErrno() != 0 {
			t.Errorf("the notice's answers are %v, want call %d's alone, the last that ran", a, first.number-1)
		}
		folder := nodefiles.ClusterFolder(hub.services.volume(), "db", "/data")
		if _, err := os.Stat(filepath.Join(folder, fmt.Sprintf("file%d", first.number-1))); err != nil {
			t.Errorf("the last file made: %v", err)
		}
		if _, err := os.Stat(filepath.Join(folder, fmt.Sprintf("file%d", first.number))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the file whose CREATE was refused: %v, want none", err)
		}
	})
}

// A node that serves a share changes its role, which closes its port and
// opens it again: the session goes on, with no notice. As the node stops,
// the notice comes, with the answer its caller hasn't said it has.
func TestNodeSaysWhichCallsRanOnlyAsItStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		hub := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, hub, worker), "the first node does not lead")
		id, folder := uuid.NewString(), t.TempDir()
		value, err := records.ShareValue(records.Share{ID: id, ShareRecord: &pb.ShareRecord{Name: "Media", NodeId: hub.Core.ID().String(), Path: folder}})
		if err != nil {
			t.Fatal(err)
		}
		if err := leader.Core.Write(records.ShareKey(id), value); err != nil {
			t.Fatal(err)
		}
		writeWorkload(t, leader, "app1", fmt.Appendf(nil, "[Homestead]\nCopies=1\nNodes=%s\nNetworkFolder=%s:/media\n\n[Container]\nImage=docker.io/library/busybox:1.37\n", worker.Core.ID(), id))
		s := c.openShare(t, worker, leader, "Media", func() (*pb.StorageShare, bool) {
			return &pb.StorageShare{Id: id, NodeId: hub.Core.ID().String(), At: &pb.StorageShare_Address{Address: hub.addr}}, true
		})
		s.call(createCall("before"))

		notice := s.awaitStop()
		synctest.Wait()
		if err := leader.Core.UpdateMember(hub.Core.ID(), daemon.MemberChange{Priority: new(pb.Priority_PRIORITY_NORMAL)}); err != nil {
			t.Fatal(err)
		}
		c.Eventually(holdsAStore(t, hub), hub.Name+" holds no store")
		if got := <-notice; connect.CodeOf(got.err) != connect.CodeUnavailable {
			t.Errorf("AwaitStop as the node's role changed = %v, %v; want Unavailable, and no notice", got.ShareServiceAwaitStopResponse, got.err)
		}
		s.last++
		call := &pb.ShareServiceCallRequest{ShareId: s.id, Session: s.session, Call: createCall("after"), Number: s.last}
		c.Eventually(func() bool {
			resp, err := s.share.Call(transport.WithPeer(t.Context(), s.node), call)
			return err == nil && resp.GetResult().GetErrno() == 0
		}, "the session doesn't go on over the port opened again")

		notice = s.awaitStop()
		synctest.Wait()
		c.Stop(hub)
		got := <-notice
		if got.err != nil {
			t.Fatalf("AwaitStop as the node stopped = %v, want its notice", got.err)
		}
		if a := got.GetAnswers(); len(a) != 1 || a[0].GetNumber() != s.last || a[0].GetResult().GetErrno() != 0 {
			t.Errorf("the notice's answers are %v, want call %d's alone", a, s.last)
		}
	})
}
