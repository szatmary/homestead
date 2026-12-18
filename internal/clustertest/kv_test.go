package clustertest

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
)

// The KV (daemon/kv.go), which the services in charge of its Synced folder
// serve (services/kv.go), as the daemons reach it: a node's own services,
// on their port, with their token; or, over the node client, under the
// services' prefix, the services of the node whose copy is in charge,
// through that node's daemon.

// valueID is the ID of a value these tests put in the KV.
const valueID = "0123456789abcdef0123456789abcdef"

// kvCluster is a cluster of two leader-eligible nodes, a and b, and a
// worker, w, whose KV's copy in charge, a's, has opened.
func kvCluster(t *testing.T) (c *Cluster, a, b, w *Node) {
	t.Helper()
	c = New(t)
	a = c.Init()
	b = c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
	w = c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
	c.Advance(oneRound)
	c.Eventually(leads(a, a, b, w), "the first node does not lead")
	c.Eventually(chargeOn(t, a, records.KVName, a), "the KV's copy in charge isn't "+a.Name+"'s")
	c.Eventually(func() bool {
		_, err := kvHere(a).List(t.Context(), &pb.KVListRequest{})
		return err == nil
	}, a.Name+"'s services don't serve the KV")
	return c, a, b, w
}

// kvHere is the KVService of n's own services, as n's daemon calls them:
// on their port, with their token.
func kvHere(n *Node) pbconnect.KVServiceClient {
	return pbconnect.NewKVServiceClient(connect.NewClient(connecthttp.NewTransport(n.services.HTTP(), n.services.URL())))
}

// kvFrom is the KVService of n's services as from's daemon calls them: at
// n's port, under the services' prefix, over the node client, presenting
// from's certificate.
func (c *Cluster) kvFrom(t *testing.T, from, n *Node) pbconnect.KVServiceClient {
	t.Helper()
	client := c.nodeClient(t, from.addr, nodeCertificate(t, from), n)
	client.Transport = toPeer{node: n.Core.ID(), next: client.Transport}
	return pbconnect.NewKVServiceClient(connect.NewClient(connecthttp.NewTransport(client, "https://"+n.addr+"/services")))
}

// The KV's Synced folder gets a copy in charge on a leader-eligible node as
// the cluster starts, which the services of each leader-eligible node keep
// a copy of, as of the KV's fixed creation; no node can open a session of
// it, as no container uses it, and no node runs a container of its name.
func TestTheKVFolderGetsACopyInCharge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := kvCluster(t)
		r, ok := syncedRecord(t, a, records.KVName)
		if !ok || (r.Owner != a.Core.ID() && r.Owner != b.Core.ID()) {
			t.Fatalf("the KV's synced record is %+v (%v), want its copy in charge on a leader-eligible node", r, ok)
		}
		for _, n := range []*Node{a, b} {
			c.Eventually(func() bool {
				return slices.ContainsFunc(positionsHeard(a, n), func(p membership.MirrorPosition) bool {
					return p.Container == records.KVName && p.Folder == records.KVFolder
				})
			}, n.Name+"'s services keep no copy of the KV's folder")
			mark, err := os.ReadFile(filepath.Join(nodefiles.SyncedDir(n.services.volume(), records.KVName), ".created"))
			if err != nil {
				t.Fatal(err)
			}
			if created, err := time.Parse(time.RFC3339Nano, string(mark)); err != nil || !created.Equal(records.KVCreated) {
				t.Errorf("%s's copies of the KV's folder are of the creation %q, want %v", n.Name, mark, records.KVCreated)
			}
		}
		share := storage.NewShareClient(c.h3Client(t, w, a).Client, "https://"+a.addr)
		_, err := share.Open(transport.WithPeer(t.Context(), a.Core.ID()), &pb.ShareServiceOpenRequest{ShareId: records.SyncedShareID(records.KVName, records.KVFolder).String()})
		if connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("%s's session of the KV's folder = %v, want NotFound: no node mounts it", w.Name, err)
		}
		if got := assignedTo(t, a, records.KVName); got != nil {
			t.Errorf("the KV is assigned to %v, want it never placed as a container", got)
		}
		for _, n := range []*Node{a, b, w} {
			if u := n.engine.Unit(records.KVName); u != (workload.UnitState{}) {
				t.Errorf("%s runs the unit %+v of the KV's name, want none", n.Name, u)
			}
		}
	})
}

// A value that a leader-eligible node's daemon puts while another node's
// copy of the KV's folder is in charge goes, through that node's daemon,
// to its services, which return it.
func TestTheKVIsReachedFromEveryStoreNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, _ := kvCluster(t)
		if _, err := c.kvFrom(t, b, a).Put(t.Context(), &pb.KVPutRequest{Id: valueID, Sealed: []byte("put through " + b.Name)}); err != nil {
			t.Fatalf("%s's Put of the KV, in charge on %s: %v", b.Name, a.Name, err)
		}
		got, err := kvHere(a).Get(t.Context(), &pb.KVGetRequest{Id: valueID})
		if err != nil || string(got.GetSealed()) != "put through "+b.Name {
			t.Errorf("%s's Get = %q, %v; want the value %s put", a.Name, got.GetSealed(), err, b.Name)
		}
	})
}

// A worker's certificate can't call the KV: the node in charge of its
// folder refuses a call of it from a node that holds no store, and the
// value stays unread.
func TestAWorkerCantCallTheKV(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, _, w := kvCluster(t)
		if _, err := kvHere(a).Put(t.Context(), &pb.KVPutRequest{Id: valueID, Sealed: []byte("a sealed value")}); err != nil {
			t.Fatal(err)
		}
		got, err := c.kvFrom(t, w, a).Get(t.Context(), &pb.KVGetRequest{Id: valueID})
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("%s's Get of the KV = %q, %v; want PermissionDenied", w.Name, got.GetSealed(), err)
		}
	})
}

// The KV's copy in charge, on a node that leaves, moves to the other
// leader-eligible node's copy before the node is removed, as the
// registry's does: a value put before is got after.
func TestAPlannedRemoveMovesTheKVsCharge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, _ := kvCluster(t)
		if _, err := kvHere(a).Put(t.Context(), &pb.KVPutRequest{Id: valueID, Sealed: []byte("put before the copy in charge left")}); err != nil {
			t.Fatal(err)
		}
		c.waitLevel(t, a, records.KVName, records.KVFolder, a, b)
		if forced, err := c.leaveWaiting(t, a); err != nil || forced {
			t.Fatalf("leaving = forced %v, %v; want the cluster to record the removal, and no error", forced, err)
		}
		if err := c.stoppedOnItsOwn(a); !errors.Is(err, daemon.ErrNodeRemoved) {
			t.Fatalf("the node that left stopped with %v, want daemon.ErrNodeRemoved", err)
		}
		if r, _ := syncedRecord(t, b, records.KVName); r.Owner != b.Core.ID() || r.Previous != a.Core.ID() {
			t.Fatalf("the KV's synced record is %+v, want its charge moved to %s, off %s", r, b.Name, a.Name)
		}
		var got *pb.KVGetResponse
		c.Eventually(func() bool {
			var err error
			got, err = kvHere(b).Get(t.Context(), &pb.KVGetRequest{Id: valueID})
			return err == nil
		}, b.Name+"'s services don't serve the KV")
		if string(got.GetSealed()) != "put before the copy in charge left" {
			t.Errorf("the value after the move is %q, want the one put before", got.GetSealed())
		}
	})
}
