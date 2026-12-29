package clustertest

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
)

// The KV (daemon/kv.go), which the services in charge of its Cluster folder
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
	c.awaitKV(t, a, a)
	return c, a, b, w
}

// awaitKV waits until owner's copy of the KV's folder is in charge, as
// leader records it, and owner's services serve the KV.
func (c *Cluster) awaitKV(t *testing.T, leader, owner *Node) {
	t.Helper()
	c.Eventually(chargeOn(t, leader, records.KVName, owner), "the KV's copy in charge isn't "+owner.Name+"'s")
	c.Eventually(func() bool {
		_, err := kvHere(owner).List(t.Context(), &pb.KVListRequest{})
		return err == nil
	}, owner.Name+"'s services don't serve the KV")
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

// The KV's Cluster folder gets a copy in charge on a leader-eligible node as
// the cluster starts (kvCluster), which the services of each
// leader-eligible node keep a copy of, as of the KV's fixed creation; no
// node can open a session of it, as no container uses it, and no node runs
// a container of its name.
func TestTheKVFolderGetsACopyInCharge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := kvCluster(t)
		for _, n := range []*Node{a, b} {
			c.Eventually(func() bool {
				return slices.ContainsFunc(positionsHeard(a, n), func(p membership.MirrorPosition) bool {
					return p.Container == records.KVName && p.Folder == records.KVFolder
				})
			}, n.Name+"'s services keep no copy of the KV's folder")
			mark, err := os.ReadFile(filepath.Join(nodefiles.ClusterFoldersDir(n.services.volume(), records.KVName), ".created"))
			if err != nil {
				t.Fatal(err)
			}
			if created, err := time.Parse(time.RFC3339Nano, string(mark)); err != nil || !created.Equal(records.KVCreated) {
				t.Errorf("%s's copies of the KV's folder are of the creation %q, want %v", n.Name, mark, records.KVCreated)
			}
		}
		share := storage.NewShareClient(c.h3Client(t, w, a).Client, "https://"+a.addr)
		_, err := share.Open(transport.WithPeer(t.Context(), a.Core.ID()), &pb.ShareServiceOpenRequest{ShareId: records.ClusterShareID(records.KVName, records.KVFolder).String()})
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
		if r, _ := clusterFoldersRecord(t, b, records.KVName); r.Owner != b.Core.ID() || r.Previous != a.Core.ID() {
			t.Fatalf("the KV's cluster-folders record is %+v, want its charge moved to %s, off %s", r, b.Name, a.Name)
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

// A container that names a secret runs once the secret is set, on a node that
// holds the store, which reads the value from the KV, and on a worker, whose
// member list names the value's ID; each names the Podman secret of the value
// ID that the secret's record holds, whose file in the KV holds the value,
// sealed. The value is set through the API of a leader whose copy of the KV's
// folder isn't in charge, so the leader's daemon puts it through the node
// whose copy is; and the leader, too, reads it from there to run its
// container. A new value is a new Podman secret, and each container starts
// again with it.
func TestASecretContainerRunsOnAStoreNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := kvCluster(t)
		all := []*Node{a, b, w}
		c.Advance(probation)
		updateNode(t, a, b, func(rec *pb.NodeRecord) { rec.Priority = pb.Priority_PRIORITY_PREFER })
		c.Eventually(leads(b, all...), "the member made PREFER does not lead")
		c.Advance(oneRound) // the others follow the new leader
		c.awaitKV(t, b, a)

		const secret = "shared/DB_PASSWORD"
		for name, n := range map[string]*Node{"app1": b, "app2": w} {
			writeWorkload(t, b, name, fmt.Appendf(nil, "[Homestead]\nNodes=%s\n\n[Container]\nImage=docker.io/library/busybox:1.37\nSecret=%s,type=env,target=DB_PASSWORD\n", n.Core.ID(), secret))
			c.Eventually(func() bool { return slices.Equal(assignedTo(t, b, name), []uuid.UUID{n.Core.ID()}) }, name+" is not placed on "+n.Name)
		}
		c.Advance(twoRounds)
		for name, n := range map[string]*Node{"app1": b, "app2": w} {
			if runs(n, name)() {
				t.Fatalf("%s runs %s before its secret is set", n.Name, name)
			}
			if _, ok := n.engine.Files()[name]; ok {
				t.Errorf("%s wrote the file of %s before its secret is set", n.Name, name)
			}
		}
		waiting := []workload.Status{{Name: "app1", State: workload.StateBlocked, Detail: "waiting for a secret"}}
		if got := b.Core.SelfReport().Workloads; !reflect.DeepEqual(got, waiting) {
			t.Errorf("before its secret is set, %s reports %+v, want %+v", b.Name, got, waiting)
		}

		public := c.publicAPI(t, browserAddr, b)
		write := withToken(t.Context(), newToken(t, b, auth.ScopeWrite))
		set := func(value string) {
			t.Helper()
			if _, err := public.secrets.Set(write, &pb.SecretsServiceSetRequest{Name: secret, Value: []byte(value)}); err != nil {
				t.Fatalf("SecretsService.Set through %s = %v", b.Name, err)
			}
			valueID := secretValueID(t, b, secret)
			got, err := kvHere(a).Get(t.Context(), &pb.KVGetRequest{Id: valueID})
			if err != nil {
				t.Fatalf("the KV's file of the value ID %s: %v", valueID, err)
			}
			if opened, err := secrets.OpenValue(currentKey(t, b), secret, valueID, got.GetSealed()); err != nil || string(opened) != value {
				t.Fatalf("the KV's file of the value ID %s opens to %q, %v; want %q", valueID, opened, err, value)
			}
			podman := workload.PodmanSecretName(secret, valueID)
			for name, n := range map[string]*Node{"app1": b, "app2": w} {
				c.Eventually(func() bool {
					return runs(n, name)() && bytes.Contains(n.engine.Files()[name], []byte("Secret="+podman+",")) && n.engine.Secrets()[podman] == secret
				}, fmt.Sprintf("%s does not run %s with the Podman secret %s of the value ID %s", n.Name, name, podman, valueID))
			}
		}
		set("db-9902")
		first := secretValueID(t, b, secret)
		for _, n := range []*Node{b, w} {
			n.engine.Take()
		}
		set("db-5517")
		if secretValueID(t, b, secret) == first {
			t.Fatalf("a new value kept the value ID %s", first)
		}
		for name, n := range map[string]*Node{"app1": b, "app2": w} {
			if calls := n.engine.Take(); !slices.Contains(calls, "Restart "+name) {
				t.Errorf("with a new value, %s called %q, want %s started again", n.Name, calls, name)
			}
		}
	})
}

// A container that names a secret runs on a worker, whose member list names
// the value ID alone: the worker keeps no value, and asks the node it
// follows for it at each lookup, as Podman's at the container's start, with
// the peer call. A worker refuses that call itself: it holds no store. With
// the leader stopped, the worker asks the node it follows then, which reads
// the value from the KV, whose copy in charge is its own.
func TestASecretContainerRunsOnAWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := kvCluster(t)
		all := []*Node{a, b, w}
		c.Advance(probation)
		updateNode(t, a, b, func(rec *pb.NodeRecord) { rec.Priority = pb.Priority_PRIORITY_PREFER })
		c.Eventually(leads(b, all...), "the member made PREFER does not lead")
		c.Advance(oneRound) // the others follow the new leader
		c.awaitKV(t, b, a)

		const secret = "app1/DB_PASSWORD"
		writeWorkload(t, b, "app1", fmt.Appendf(nil, "[Homestead]\nNodes=%s\n\n[Container]\nImage=docker.io/library/busybox:1.37\nSecret=%s,type=env,target=DB_PASSWORD\n", w.Core.ID(), secret))
		c.Eventually(func() bool { return slices.Equal(assignedTo(t, b, "app1"), []uuid.UUID{w.Core.ID()}) }, "app1 is not placed on "+w.Name)
		public := c.publicAPI(t, browserAddr, b)
		if _, err := public.secrets.Set(withToken(t.Context(), newToken(t, b, auth.ScopeWrite)), &pb.SecretsServiceSetRequest{Name: secret, Value: []byte("db-9902")}); err != nil {
			t.Fatalf("SecretsService.Set through %s = %v", b.Name, err)
		}
		podman := workload.PodmanSecretName(secret, secretValueID(t, b, secret))
		c.Eventually(func() bool {
			return runs(w, "app1")() && bytes.Contains(w.engine.Files()["app1"], []byte("Secret="+podman+","))
		}, w.Name+" does not run app1 with the Podman secret of the value ID")
		lookup := func() bool {
			value, err := w.Core.LocalSecretValue(t.Context(), secret)
			return err == nil && string(value) == "db-9902"
		}
		if !lookup() {
			value, err := w.Core.LocalSecretValue(t.Context(), secret)
			t.Fatalf("%s's lookup of %s = %q, %v; want the value, from %s", w.Name, secret, value, err, b.Name)
		}

		asked := c.peerService(t, b.addr, nodeCertificate(t, b), b, w.addr)
		_, err := asked.SecretValue(transport.WithPeer(t.Context(), w.Core.ID()), &pb.SecretValueRequest{Name: secret})
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("%s asked for a value = %v, want FailedPrecondition: it holds no store", w.Name, err)
		}

		c.Stop(b)
		c.Advance(11 * time.Second)
		c.Eventually(leads(a, a, w), "the other leader-eligible node does not take over")
		c.Eventually(lookup, w.Name+" gets no value from "+a.Name+" once the leader stopped")
	})
}

// secretValueID is the value ID that the record of the container's secret
// name in n's store holds.
func secretValueID(t *testing.T, n *Node, name string) string {
	t.Helper()
	rec, err := records.CheckedSecret(held(t, n, records.SecretKey(name)))
	if err != nil {
		t.Fatal(err)
	}
	return rec.GetValueId()
}

// The leader sweeps the KV every ten minutes: a file that no secret record
// names, found so in one sweep, is kept until the next, where it goes; a
// file a record names stays.
func TestTheLeaderSweepsTheKVEveryTenMinutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, _, _ := kvCluster(t)
		public := c.publicAPI(t, browserAddr, a)
		write := withToken(t.Context(), newToken(t, a, auth.ScopeWrite))
		if _, err := public.secrets.Set(write, &pb.SecretsServiceSetRequest{Name: "app1/DB_PASSWORD", Value: []byte("db-9902")}); err != nil {
			t.Fatal(err)
		}
		named := secretValueID(t, a, "app1/DB_PASSWORD")
		if _, err := kvHere(a).Put(t.Context(), &pb.KVPutRequest{Id: valueID, Sealed: []byte("a value no record names")}); err != nil {
			t.Fatal(err)
		}
		listed := func() []string {
			t.Helper()
			resp, err := kvHere(a).List(t.Context(), &pb.KVListRequest{})
			if err != nil {
				t.Fatal(err)
			}
			return resp.GetIds()
		}
		both := []string{named, valueID}
		slices.Sort(both)
		c.Advance(10 * time.Minute) // one sweep, which finds the file unnamed
		if got := listed(); !slices.Equal(got, both) {
			t.Fatalf("after one sweep the KV holds %q, want %q", got, both)
		}
		c.Advance(10 * time.Minute) // the next, which finds it unnamed again
		c.Eventually(func() bool { return slices.Equal(listed(), []string{named}) }, "the second sweep keeps the file no record names")
		c.Advance(30 * time.Minute)
		if got := listed(); !slices.Equal(got, []string{named}) {
			t.Errorf("three sweeps later the KV holds %q, want %s alone", got, named)
		}
	})
}
