package clustertest

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/placement"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/transport"
)

// clusterFile is the file of a container of one copy, placed on one of
// nodes, with the Cluster folder /data.
func clusterFile(nodes ...*Node) []byte {
	ids := make([]string, len(nodes))
	for i, n := range nodes {
		ids[i] = n.Core.ID().String()
	}
	return fmt.Appendf(nil, "[Homestead]\nCopies=1\nNodes=%s\nClusterFolder=/data\n\n[Container]\nImage=docker.io/library/busybox:1.37\n", strings.Join(ids, " "))
}

// clusterFoldersRecord returns the cluster-folders record of the container name
// in n's store, and false if it holds none.
func clusterFoldersRecord(t *testing.T, n *Node, name string) (records.ClusterFolders, bool) {
	t.Helper()
	all, err := records.ClusterFoldersAll(n.Core.Store())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(all, func(r records.ClusterFolders) bool { return r.Name == name })
	if i < 0 {
		return records.ClusterFolders{}, false
	}
	return all[i], true
}

// putInCharge has leader write the cluster-folders record of the container name,
// which has none yet, putting owner's copy in charge of its Cluster
// folders: the leader keeps it there while owner is connected.
func putInCharge(t *testing.T, leader *Node, name string, owner *Node) {
	t.Helper()
	r, err := records.NextClusterFolders(name, records.ClusterFolders{}, false, owner.Core.ID(), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := leader.Core.Write(r.Key, r.Value); err != nil {
		t.Fatal(err)
	}
}

// shareSession is a session of a share, as a node's storage-client opens it
// (openShare): of a container's Cluster folder (openClusterFolders), or of a
// folder on a node.
type shareSession struct {
	t       *testing.T
	share   pbconnect.ShareServiceClient
	node    uuid.UUID // the copy in charge's
	id      string    // the share's
	session string
	last    uint64 // the number of the last call made
}

// openClusterFolders opens a session of the Cluster folder path of the container
// name, as n's storage-client does: over QUIC, at the copy in charge that
// the last mount n's daemon asked for names (storageClient.clusterShare).
// It waits until the daemon has asked for one, and the copy in charge's
// services let n in, logging each new refusal, for a test that fails.
// checker's member list checks the copy in charge's node.
func (c *Cluster) openClusterFolders(t *testing.T, n, checker *Node, name, path string) *shareSession {
	t.Helper()
	return c.openShare(t, n, checker, name+"'s "+path, func() (*pb.StorageShare, bool) { return n.storage.clusterShare(name, path) })
}

// openShare opens a session of the share find finds, which what names, as
// openClusterFolders does, once find finds it, and its server lets n in.
func (c *Cluster) openShare(t *testing.T, n, checker *Node, what string, find func() (*pb.StorageShare, bool)) *shareSession {
	t.Helper()
	h3 := c.h3Client(t, n, checker).Client
	var s *shareSession
	var refused string
	c.Eventually(func() bool {
		share, ok := find()
		if !ok {
			return false
		}
		node := uuid.MustParse(share.GetNodeId())
		client := storage.NewShareClient(h3, "https://"+share.GetAddress())
		resp, err := client.Open(transport.WithPeer(t.Context(), node), &pb.ShareServiceOpenRequest{ShareId: share.GetId()})
		if err != nil {
			if err.Error() != refused {
				refused = err.Error()
				t.Logf("%s's session of %s at %s: %v", n.Name, what, share.GetAddress(), err)
			}
			return false
		}
		s = &shareSession{t: t, share: client, node: node, id: share.GetId(), session: resp.GetSession()}
		return true
	}, n.Name+" opens no session of "+what)
	return s
}

// try runs req in the session, and returns its result, failing the test
// if it doesn't run.
func (s *shareSession) try(req *pb.FileCallRequest) *pb.FileCallResponse {
	s.t.Helper()
	s.last++
	resp, err := s.share.Call(transport.WithPeer(s.t.Context(), s.node), &pb.ShareServiceCallRequest{ShareId: s.id, Session: s.session, Call: req, Number: s.last})
	if err != nil {
		s.t.Fatalf("%v %s: %v", req.GetOp(), req.GetPath(), err)
	}
	return resp.GetResult()
}

// call runs req in the session, and returns its result, failing the test
// if it doesn't run, or fails.
func (s *shareSession) call(req *pb.FileCallRequest) *pb.FileCallResponse {
	s.t.Helper()
	result := s.try(req)
	if errno := result.GetErrno(); errno != 0 {
		s.t.Fatalf("%v %s: %v", req.GetOp(), req.GetPath(), syscall.Errno(errno))
	}
	return result
}

// write makes the file name in the folder, with data, and syncs it: FSYNC
// returns once another copy holds it too.
func (s *shareSession) write(name string, data []byte) {
	s.t.Helper()
	h := s.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: name, Flags: &pb.FileOpenFlags{Write: true, Exclusive: true}, Mode: 0o644}).GetHandle()
	if written := s.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: h, Data: data}).GetWritten(); int(written) != len(data) {
		s.t.Fatalf("WRITE %s wrote %d bytes of %d", name, written, len(data))
	}
	s.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: h})
	s.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: h})
}

// read returns what the file name in the folder holds.
func (s *shareSession) read(name string) []byte {
	s.t.Helper()
	h := s.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: name, Flags: &pb.FileOpenFlags{}}).GetHandle()
	data := s.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_READ, Handle: h, Size: 4096}).GetData()
	s.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: h})
	return data
}

// A container on a worker, which keeps no copy, uses its Cluster folder
// over the network, at the copy in charge on a leader-eligible node: what
// it writes on one worker it reads back once it has moved to another, as
// the first went away.
func TestContainerOnAWorkerUsesItsClusterFolder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		hub := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		first := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		second := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, hub, first, second), "the first node does not lead")
		writeWorkload(t, leader, "db", clusterFile(first, second))
		c.Eventually(func() bool { return len(assignedTo(t, leader, "db")) == 1 }, "the leader does not place db")
		if assignedTo(t, leader, "db")[0] == second.Core.ID() {
			first, second = second, first
		}
		c.Eventually(runs(first, "db"), first.Name+" does not run db")
		if r, ok := clusterFoldersRecord(t, leader, "db"); !ok || (r.Owner != leader.Core.ID() && r.Owner != hub.Core.ID()) {
			t.Fatalf("db's cluster-folders record is %+v (%v), want its copy in charge on a leader-eligible node", r, ok)
		}

		c.openClusterFolders(t, first, leader, "db", "/data").write("note", []byte("written on the first worker"))
		c.Stop(first)
		c.Advance(placement.MoveAfter + 2*oneRound)
		c.Eventually(runs(second, "db"), second.Name+" does not run db, which moved to it")
		if got := c.openClusterFolders(t, second, leader, "db", "/data").read("note"); string(got) != "written on the first worker" {
			t.Errorf("on the second worker, db reads %q, want what it wrote on the first", got)
		}
	})
}

// The copy in charge of a container's Cluster folder going away moves the
// charge, once it has been gone for placement.MoveAfter, to another copy,
// which holds what it synced; the container's node then mounts the folder
// from there, at the next generation, and reads what it wrote before, with
// no hand work.
func TestClusterMountFollowsTheNewCopyInCharge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		hubs := []*Node{c.AddMember(pb.Priority_PRIORITY_NORMAL, 3), c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)}
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, hubs[0], hubs[1], worker), "the first node does not lead")
		writeWorkload(t, leader, "db", clusterFile(worker))
		c.Eventually(runs(worker, "db"), worker.Name+" does not run db")
		c.openClusterFolders(t, worker, leader, "db", "/data").write("note", []byte("written before"))

		r, ok := clusterFoldersRecord(t, leader, "db")
		if !ok {
			t.Fatal("the leader holds no cluster-folders record of db")
		}
		copies := append([]*Node{leader}, hubs...)
		i := slices.IndexFunc(copies, func(n *Node) bool { return n.Core.ID() == r.Owner })
		if i < 0 {
			t.Fatalf("db's copy in charge is on node %s, want a leader-eligible one", r.Owner)
		}
		gone := copies[i]
		left := slices.Delete(slices.Clone(copies), i, i+1)
		c.Stop(gone)
		c.Advance(placement.MoveAfter + 2*oneRound)
		c.Eventually(func() bool {
			share, ok := worker.storage.clusterShare("db", "/data")
			return ok && share.GetNodeId() != gone.Core.ID().String() && share.GetGeneration() == 2
		}, worker.Name+" does not mount db's /data from a new copy in charge")
		if got := c.openClusterFolders(t, worker, left[0], "db", "/data").read("note"); string(got) != "written before" {
			t.Errorf("from the new copy in charge, db reads %q, want what it wrote before", got)
		}
	})
}

// A copy in charge of a container's Cluster folder whose node stays
// connected, but whose services stop answering, loses the charge once
// they have been silent for placement.MoveAfter, as one whose node has
// gone: another copy, which holds what it synced, takes charge, and the
// container's node mounts the folder from there, at the next generation.
func TestClusterMountFollowsTheChargeOffSilentServices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, leader, hub, _, worker := clusterCharge(t)
		if err := hub.services.breakDown(); err != nil {
			t.Fatal(err)
		}
		c.Advance(placement.MoveAfter + 2*oneRound)
		c.Eventually(func() bool {
			share, ok := worker.storage.clusterShare("db", "/data")
			return ok && share.GetNodeId() != hub.Core.ID().String() && share.GetGeneration() == 2
		}, worker.Name+" does not mount db's /data from a new copy in charge")
		if !slices.ContainsFunc(leader.Core.Table().Connected(), func(p membership.Peer) bool { return p.From == hub.Core.ID() }) {
			t.Errorf("%s, whose services were silent, is not connected: the test wants it connected", hub.Name)
		}
		if got := c.openClusterFolders(t, worker, leader, "db", "/data").read("note"); string(got) != "written before" {
			t.Errorf("from the new copy in charge, db reads %q, want what it wrote before", got)
		}
	})
}

// A container removed with its data takes the copies of its Cluster
// folders with it, from every leader-eligible node's services; one made
// again under its name starts with its folders empty.
func TestContainerRemovedWithItsDataLeavesNoCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		hub := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, hub, worker), "the first node does not lead")
		passwordSet(t, leader)
		public := c.publicAPI(t, browserAddr, leader)
		write := withToken(t.Context(), newToken(t, leader, auth.ScopeWrite))
		writeWorkload(t, leader, "db", clusterFile(worker))
		c.Eventually(runs(worker, "db"), worker.Name+" does not run db")
		c.openClusterFolders(t, worker, leader, "db", "/data").write("note", []byte("the first db's"))
		c.waitLevel(t, leader, "db", "/data", leader, hub)

		if _, err := public.workloads.Remove(write, &pb.WorkloadsServiceRemoveRequest{Name: "db", DeleteData: true}); err != nil {
			t.Fatal(err)
		}
		for _, n := range []*Node{leader, hub} {
			c.Eventually(func() bool {
				for _, dir := range []string{nodefiles.ClusterFoldersDir(n.services.volume(), "db"), nodefiles.ClusterLogDir(n.services.volume(), "db")} {
					if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
						return false
					}
				}
				return true
			}, n.Name+"'s services keep the copies of db, removed with its data")
		}

		writeWorkload(t, leader, "db", clusterFile(worker))
		c.Eventually(runs(worker, "db"), worker.Name+" does not run db, made again")
		open := &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: "note", Flags: &pb.FileOpenFlags{}}
		if errno := syscall.Errno(c.openClusterFolders(t, worker, leader, "db", "/data").try(open).GetErrno()); errno != syscall.ENOENT {
			t.Errorf("db, made again, opens the first db's note: %v, want ENOENT", errno)
		}
	})
}

// positionsHeard returns how far n's copies of Cluster folders have come, as
// leader last heard it: from its own services if n is leader, and from
// n's latest heartbeat otherwise.
func positionsHeard(leader, n *Node) []membership.MirrorPosition {
	if n == leader {
		return leader.Core.SelfReport().Mirrors
	}
	p, ok := leader.Core.Table().Peer(n.Core.ID())
	if !ok {
		return nil
	}
	return p.Mirrors
}

// waitLevel waits, as the cluster's clock moves on, until leader hears
// that the copy of each of copies of the container name's Cluster folder at
// path holds what the copy in charge's does, a log of calls, with none
// catching up or differing: any of them may then take charge.
func (c *Cluster) waitLevel(t *testing.T, leader *Node, name, path string, copies ...*Node) {
	t.Helper()
	level := func() bool {
		var first membership.MirrorPosition
		for i, n := range copies {
			ps := positionsHeard(leader, n)
			j := slices.IndexFunc(ps, func(p membership.MirrorPosition) bool { return p.Container == name && p.Folder == path })
			if j < 0 || ps[j].LogNumber == 0 || ps[j].CatchingUp || ps[j].Differs {
				return false
			}
			if i == 0 {
				first = ps[j]
			} else if ps[j].Compare(first) != 0 {
				return false
			}
		}
		return true
	}
	for waited := time.Duration(0); waited < placement.MoveAfter; waited += oneRound {
		c.Advance(oneRound)
		if level() {
			return
		}
	}
	t.Fatalf("the copies of %s's %s are not level, as %s hears them", name, path, leader.Name)
}

// block has n's Doctor find that its Podman doesn't work, as on a machine
// whose Podman broke, and waits until leader, which places the containers
// and the charge of the Cluster folders, finds it so: neither goes to n
// then.
func (c *Cluster) block(t *testing.T, leader, n *Node) {
	t.Helper()
	n.engine.SetChecks(noPodman)
	for waited := time.Duration(0); waited < placement.MoveAfter; waited += oneRound {
		c.Advance(oneRound)
		checks := leader.Core.SelfReport().Checks
		if n != leader {
			p, _ := leader.Core.Table().Peer(n.Core.ID())
			checks = p.Checks
		}
		if _, blocked := doctor.Blocking(checks); blocked {
			return
		}
	}
	t.Fatalf("%s does not find %s blocked", leader.Name, n.Name)
}
