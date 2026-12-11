package api

import (
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// pairedFile is a one-copy container that keeps /data on node.
func pairedFile(node uuid.UUID, paths ...string) string {
	var b strings.Builder
	b.WriteString("[Homestead]\nCopies=1\n")
	for _, p := range paths {
		b.WriteString("PairedStorage=" + p + "\n")
	}
	b.WriteString("PairedStorageNode=" + node.String() + "\n\n[Container]\nImage=docker.io/library/busybox:1.37\n")
	return b.String()
}

// addStorageNode stores an APPROVED node of the operating system os.
func (n *fakeNode) addStorageNode(t *testing.T, name, os string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	n.addNode(t, id, name, pb.NodeState_NODE_STATE_APPROVED)
	rec, ok, err := records.Node(n.st, id)
	if err != nil || !ok {
		t.Fatalf("the node record: %v, %v", ok, err)
	}
	rec.Facts = &pb.Facts{Os: os}
	n.putNode(t, rec)
	return id
}

// writePaired stores a paired record, as the leader does, and returns it.
func (n *fakeNode) writePaired(t *testing.T, container string, node uuid.UUID, erase bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	value, err := records.PairedValue(id, &pb.PairedRecord{Container: container, NodeId: node.String(), Created: []string{"/data"}, Erase: erase})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Write(store.Key{Kind: store.KindPaired, ID: id.String()}, value, false); err != nil {
		t.Fatal(err)
	}
	return id
}

func (n *fakeNode) paired(t *testing.T, id uuid.UUID) records.Paired {
	t.Helper()
	all, err := records.PairedRecords(n.st)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range all {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("no paired record %s", id)
	return records.Paired{}
}

func TestCreatePairedNodeMustBeApprovedLinux(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	create := func(node uuid.UUID) error {
		_, err := s.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "db", Source: fileSource(pairedFile(node, "/data"))})
		return err
	}
	pending := uuid.New()
	n.addNode(t, pending, "pending", pb.NodeState_NODE_STATE_PENDING)
	wantCode(t, "Create on a pending node", create(pending), connect.CodeInvalidArgument, "no approved node has the ID "+pending.String())
	stranger := uuid.New()
	wantCode(t, "Create on an unknown node", create(stranger), connect.CodeInvalidArgument, "no approved node has the ID "+stranger.String())
	mac := n.addStorageNode(t, "mac", "darwin")
	wantCode(t, "Create on a Mac", create(mac), connect.CodeInvalidArgument, "paired storage can't be kept on a Mac yet")
	linux := n.addStorageNode(t, "box", "linux")
	if err := create(linux); err != nil {
		t.Fatalf("Create on a Linux node: %v", err)
	}
}

func TestUpdateRefusesMovingPairedStorage(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	a, b := n.addStorageNode(t, "a", "linux"), n.addStorageNode(t, "b", "linux")
	version := create(t, s, "db", pairedFile(a, "/data"))
	_, err := s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "db", Version: version, Source: fileSource(pairedFile(b, "/data"))})
	wantCode(t, "Update to another storage node", err, connect.CodeFailedPrecondition, "moving paired storage to another node isn't supported yet")

	// More paths on the same node, and none at all, are fine.
	resp, err := s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "db", Version: version, Source: fileSource(pairedFile(a, "/data", "/more"))})
	if err != nil {
		t.Fatalf("Update with another path: %v", err)
	}
	none := "[Homestead]\nCopies=1\n[Container]\nImage=docker.io/library/busybox:1.37\n"
	if _, err := s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "db", Version: resp.GetVersion(), Source: fileSource(none)}); err != nil {
		t.Fatalf("Update dropping every path: %v", err)
	}
}

func TestUpdateTakesNewNodeWhenOldRemoved(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	a, b := n.addStorageNode(t, "a", "linux"), n.addStorageNode(t, "b", "linux")
	version := create(t, s, "db", pairedFile(a, "/data"))
	n.removeNode(t, a)
	if _, err := s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "db", Version: version, Source: fileSource(pairedFile(b, "/data"))}); err != nil {
		t.Fatalf("Update after the old storage node was removed: %v", err)
	}
}

func TestRemoveKeepsData(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	node := n.addStorageNode(t, "box", "linux")
	create(t, s, "db", pairedFile(node, "/data"))
	id := n.writePaired(t, "db", node, false)
	if got := list(t, s).GetKept(); len(got) != 0 {
		t.Fatalf("kept while the container uses it = %v, want none", got)
	}
	if _, err := s.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "db"}); err != nil {
		t.Fatal(err)
	}
	want := &pb.KeptStorage{Id: id.String(), Container: "db", NodeId: node.String()}
	if got := list(t, s).GetKept(); len(got) != 1 || !proto.Equal(got[0], want) {
		t.Errorf("kept after Remove = %v, want %v", got, want)
	}
	if n.paired(t, id).Erase {
		t.Error("Remove without delete_data marked the storage for erasure")
	}
}

func TestRemoveDeleteDataMarksErase(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	node := n.addStorageNode(t, "box", "linux")
	create(t, s, "db", pairedFile(node, "/data"))
	id := n.writePaired(t, "db", node, false)
	create(t, s, "plain", string(whoami))
	if _, err := s.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "plain", DeleteData: true}); err != nil {
		t.Fatalf("Remove of a container without paired storage, with delete_data: %v", err)
	}
	if _, err := s.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "db", DeleteData: true}); err != nil {
		t.Fatal(err)
	}
	want := &pb.KeptStorage{Id: id.String(), Container: "db", NodeId: node.String(), Deleting: true}
	if got := list(t, s).GetKept(); len(got) != 1 || !proto.Equal(got[0], want) {
		t.Errorf("kept after Remove with delete_data = %v, want %v", got, want)
	}
}

func TestDeleteStorage(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	node := n.addStorageNode(t, "box", "linux")
	create(t, s, "db", pairedFile(node, "/data"))
	inUse := n.writePaired(t, "db", node, false)
	orphan := n.writePaired(t, "old", node, false)

	del := func(id string) error {
		_, err := s.DeleteStorage(t.Context(), &pb.WorkloadsServiceDeleteStorageRequest{Id: id})
		return err
	}
	unknown := uuid.NewString()
	wantCode(t, "DeleteStorage of an unknown ID", del(unknown), connect.CodeNotFound, "no kept storage has the ID "+unknown)
	wantCode(t, "DeleteStorage of a name", del("db"), connect.CodeNotFound, "no kept storage has the ID db")
	wantCode(t, "DeleteStorage of storage in use", del(inUse.String()), connect.CodeFailedPrecondition, "db still uses it")
	if n.paired(t, inUse).Erase {
		t.Error("DeleteStorage marked storage in use")
	}
	for range 2 { // asking twice is no error
		if err := del(orphan.String()); err != nil {
			t.Fatalf("DeleteStorage of kept storage: %v", err)
		}
	}
	if !n.paired(t, orphan).Erase {
		t.Error("DeleteStorage did not mark kept storage for erasure")
	}
	got := list(t, s).GetKept()
	if len(got) != 1 || got[0].GetId() != orphan.String() || !got[0].GetDeleting() {
		t.Errorf("kept = %v, want the orphan, deleting", got)
	}
}

func TestFieldsCarryPaired(t *testing.T) {
	node := uuid.New()
	file := pairedFile(node, "/data", "/data/db")
	s := newFakeNode(t).service(t)
	resp, err := s.FieldsFromFile(t.Context(), &pb.WorkloadsServiceFieldsFromFileRequest{File: file})
	if err != nil {
		t.Fatal(err)
	}
	f := resp.GetFields()
	if got := f.GetPairedPaths(); len(got) != 2 || got[0] != "/data" || got[1] != "/data/db" || f.GetPairedNode() != node.String() {
		t.Fatalf("FieldsFromFile fields = %v, want the paths and node of the file", f)
	}
	made, err := s.FileFromFields(t.Context(), &pb.WorkloadsServiceFileFromFieldsRequest{Fields: f})
	if err != nil {
		t.Fatal(err)
	}
	if got := made.GetFile(); !strings.Contains(got, "PairedStorage=/data\nPairedStorage=/data/db\nPairedStorageNode="+node.String()+"\n") {
		t.Errorf("FileFromFields = %q, want the paired lines", got)
	}
}
