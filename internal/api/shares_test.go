package api

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/shares"
	"github.com/szatmary/homestead/internal/store"
)

// holdKey gives n a keyring that holds the cluster's current data key.
func (n *fakeNode) holdKey(t *testing.T) {
	t.Helper()
	id, err := nodefiles.NewIdentity("node")
	if err != nil {
		t.Fatal(err)
	}
	dk := secrets.NewDataKey()
	k, wrap, err := secrets.WrapRecord(dk, "home", id.ID, id.WrapKey.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.st.Put(n.stamp, k, wrap, false); err != nil {
		t.Fatal(err)
	}
	n.putSetting(t, records.SettingCurrentDataKey, dk.ID)
	n.keys = secrets.NewKeyring(id, "home")
	if unusable, err := n.keys.Refresh(n.st); err != nil || len(unusable) != 0 {
		t.Fatalf("Refresh = %v, %v", unusable, err)
	}
}

// putSetting stores the setting name with value.
func (n *fakeNode) putSetting(t *testing.T, name, value string) {
	t.Helper()
	v, err := proto.Marshal(&pb.SettingRecord{Name: name, Value: value})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.st.Put(n.stamp, store.Key{Kind: store.KindSetting, ID: name}, v, false); err != nil {
		t.Fatal(err)
	}
}

// shareTester stands in for testing a share from this node: it records each
// login, and answers with err.
type shareTester struct {
	logins []shares.Login
	err    error
	during func() // run during each test, when set
}

func (st *shareTester) test(_ context.Context, l shares.Login) error {
	st.logins = append(st.logins, l)
	if st.during != nil {
		st.during()
	}
	return st.err
}

// sharesFixture is a SharesService on a node that holds the data key, and
// the stand-in for its tests.
func sharesFixture(t *testing.T) (*fakeNode, sharesService, *shareTester) {
	t.Helper()
	n := newFakeNode(t)
	n.holdKey(t)
	tester := &shareTester{}
	return n, sharesService{node: n, test: tester.test}, tester
}

func media() *pb.SharesServiceSaveRequest {
	return &pb.SharesServiceSaveRequest{Name: "Media", Machine: "nas.example", Share: "media", User: "alice", Password: "pw"}
}

func save(t *testing.T, s sharesService, req *pb.SharesServiceSaveRequest) string {
	t.Helper()
	resp, err := s.Save(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetId()
}

// storedShare returns the share record of id, and its password opened.
func (n *fakeNode) storedShare(t *testing.T, id string) (records.Share, string) {
	t.Helper()
	r, ok, err := n.st.Get(records.ShareKey(id))
	if err != nil || !ok {
		t.Fatalf("share %s: ok %v, %v", id, ok, err)
	}
	s, err := records.CheckedShare(r)
	if err != nil {
		t.Fatal(err)
	}
	password, err := n.keys.OpenSharePassword(s)
	if err != nil {
		t.Fatal(err)
	}
	return s, password
}

// Save tests a new share with what it was given, stores it with its
// password sealed, and the view lists it with no password.
func TestSaveAddsAShareOnceItTests(t *testing.T) {
	n, s, tester := sharesFixture(t)
	id := save(t, s, media())
	if _, err := uuid.Parse(id); err != nil {
		t.Fatalf("Save's ID %q is no UUID: %v", id, err)
	}
	want := shares.Login{Machine: "nas.example", Share: "media", User: "alice", Password: "pw"}
	if len(tester.logins) != 1 || tester.logins[0] != want {
		t.Fatalf("tested %v, want %v", tester.logins, want)
	}
	if _, password := n.storedShare(t, id); password != "pw" {
		t.Errorf("the stored password opens to %q, want pw", password)
	}
	view, err := n.service(t).view()
	if err != nil {
		t.Fatal(err)
	}
	got := view.GetShares()
	if len(got) != 1 || got[0].GetId() != id || got[0].GetName() != "Media" || got[0].GetMachine() != "nas.example" || got[0].GetShare() != "media" || got[0].GetUser() != "alice" {
		t.Errorf("the view's shares = %v, want Media", got)
	}
}

func TestSaveRefusesABadShareWithoutTestingIt(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*pb.SharesServiceSaveRequest)
		want   string
	}{
		"no name":                  {func(r *pb.SharesServiceSaveRequest) { r.Name = "" }, "the name is empty"},
		"a bad machine":            {func(r *pb.SharesServiceSaveRequest) { r.Machine = "nas/media" }, "the machine has a"},
		"a bad share":              {func(r *pb.SharesServiceSaveRequest) { r.Share = "a|b" }, "the share has a |"},
		"no user":                  {func(r *pb.SharesServiceSaveRequest) { r.User = "" }, "the user is empty"},
		"a new share, no password": {func(r *pb.SharesServiceSaveRequest) { r.Password = "" }, "the password is empty"},
	} {
		t.Run(name, func(t *testing.T) {
			n, s, tester := sharesFixture(t)
			req := media()
			c.change(req)
			_, err := s.Save(t.Context(), req)
			wantCode(t, "Save", err, connect.CodeInvalidArgument, c.want)
			if len(tester.logins) != 0 {
				t.Errorf("tested %v, want no test", tester.logins)
			}
			if got, err := records.Shares(n.st); err != nil || len(got) != 0 {
				t.Errorf("shares = %v, %v; want none", got, err)
			}
		})
	}
}

// A share that fails its test is not saved, and the reason is the test's.
func TestSaveStopsWhenTheTestFails(t *testing.T) {
	n, s, tester := sharesFixture(t)
	tester.err = errors.New("wrong user or password")
	_, err := s.Save(t.Context(), media())
	wantCode(t, "Save", err, connect.CodeFailedPrecondition, "wrong user or password")
	if got, err := records.Shares(n.st); err != nil || len(got) != 0 {
		t.Errorf("shares = %v, %v; want none", got, err)
	}
}

// No two shares have one name, in any case; a share keeps its own.
func TestSaveRefusesANameTaken(t *testing.T) {
	_, s, tester := sharesFixture(t)
	id := save(t, s, media())
	other := media()
	other.Name = "MEDIA"
	_, err := s.Save(t.Context(), other)
	wantCode(t, "Save", err, connect.CodeAlreadyExists, "a share is already named Media")
	if len(tester.logins) != 1 {
		t.Errorf("tested %d times, want once: the name is checked first", len(tester.logins))
	}
	renamed := media()
	renamed.Id, renamed.Name = id, "MEDIA"
	save(t, s, renamed)
}

// An edit with no password keeps the share's, and tests with it, while the
// machine and the user stay; one that changes either needs the password, so
// the share's never goes to another machine or user. An edit with a password
// replaces it.
func TestSaveEditsAShare(t *testing.T) {
	n, s, tester := sharesFixture(t)
	id := save(t, s, media())
	edit := media()
	edit.Id, edit.Name, edit.Share, edit.Password = id, "Films", "films", ""
	if got := save(t, s, edit); got != id {
		t.Fatalf("Save of an edit = %s, want its ID %s", got, id)
	}
	if got := tester.logins[1]; got.Share != "films" || got.Password != "pw" {
		t.Errorf("tested %v, want the new share with the old password", got)
	}
	stored, password := n.storedShare(t, id)
	if stored.GetName() != "Films" || stored.GetShare() != "films" || password != "pw" {
		t.Errorf("stored %v with password %q, want the new name and share, and the old password", stored, password)
	}
	for what, change := range map[string]func(*pb.SharesServiceSaveRequest){
		"machine": func(r *pb.SharesServiceSaveRequest) { r.Machine = "192.0.2.10" },
		"user":    func(r *pb.SharesServiceSaveRequest) { r.User = "bob" },
	} {
		moved := proto.CloneOf(edit)
		change(moved)
		_, err := s.Save(t.Context(), moved)
		wantCode(t, "Save of a new "+what+" with no password", err, connect.CodeInvalidArgument, "password needed")
	}
	if len(tester.logins) != 2 {
		t.Errorf("tested %d times, want no test of an edit that needs the password", len(tester.logins))
	}
	edit.Machine, edit.Password = "192.0.2.10", "new"
	save(t, s, edit)
	if stored, password := n.storedShare(t, id); stored.GetMachine() != "192.0.2.10" || password != "new" {
		t.Errorf("stored %v with password %q, want the new machine and password new", stored, password)
	}
}

func TestSaveOfAnUnknownShareIsNotFound(t *testing.T) {
	_, s, _ := sharesFixture(t)
	edit := media()
	edit.Id = uuid.NewString()
	_, err := s.Save(t.Context(), edit)
	wantCode(t, "Save", err, connect.CodeNotFound, "no share has the ID")
}

// A share that changes while it is tested is not overwritten.
func TestSaveAbortsWhenTheShareChangedDuringItsTest(t *testing.T) {
	n, s, tester := sharesFixture(t)
	id := save(t, s, media())
	tester.during = func() {
		changed := media()
		changed.Id, changed.User = id, "bob"
		tester.during = nil
		save(t, s, changed)
	}
	edit := media()
	edit.Id, edit.Machine = id, "192.0.2.10"
	_, err := s.Save(t.Context(), edit)
	wantCode(t, "Save", err, connect.CodeAborted, "changed while it was tested")
	if stored, _ := n.storedShare(t, id); stored.GetUser() != "bob" || stored.GetMachine() != "nas.example" {
		t.Errorf("stored %v, want the change made during the test", stored)
	}
}

func TestRemoveRemovesAShare(t *testing.T) {
	n, s, _ := sharesFixture(t)
	id := save(t, s, media())
	if _, err := s.Remove(t.Context(), &pb.SharesServiceRemoveRequest{Id: id}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := n.st.Get(store.Key{Kind: store.KindShare, ID: id}); ok || err != nil {
		t.Errorf("after Remove, the share is there: %v, %v", ok, err)
	}
	_, err := s.Remove(t.Context(), &pb.SharesServiceRemoveRequest{Id: id})
	wantCode(t, "Remove", err, connect.CodeNotFound, "no share has the ID")
}

// remoteFile is a container with a Remote folder of the share id at /media.
func remoteFile(id string) string {
	return "[Homestead]\nRemote=" + id + "/Movies:/media\n\n[Container]\nImage=docker.io/library/busybox:1.37\n"
}

// A container names a share that exists, which the view says it uses; a
// share in use is not removed, and one no longer used is.
func TestSharesInUse(t *testing.T) {
	n, s, _ := sharesFixture(t)
	id := save(t, s, media())
	w := n.service(t)
	_, err := w.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "jellyfin", Source: fileSource(remoteFile(uuid.NewString()))})
	wantCode(t, "Create naming no share", err, connect.CodeInvalidArgument, "no share has the ID")
	create(t, w, "jellyfin", remoteFile(id))
	create(t, w, "plex", remoteFile(id))
	view, err := w.view()
	if err != nil {
		t.Fatal(err)
	}
	if got := view.GetShares()[0].GetUsedBy(); len(got) != 2 || got[0] != "jellyfin" || got[1] != "plex" {
		t.Errorf("used by %q, want jellyfin and plex", got)
	}
	_, err = s.Remove(t.Context(), &pb.SharesServiceRemoveRequest{Id: id})
	wantCode(t, "Remove", err, connect.CodeFailedPrecondition, "used by jellyfin, plex")
	for _, name := range []string{"jellyfin", "plex"} {
		if _, err := w.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Remove(t.Context(), &pb.SharesServiceRemoveRequest{Id: id}); err != nil {
		t.Errorf("Remove once no container uses it = %v", err)
	}
}

// A share removed between a save's read and its write isn't named: the
// check that the share exists is made with the write, under the node's
// write lock, as Remove checks that no container uses it.
func TestSaveChecksTheShareWithTheWrite(t *testing.T) {
	n, s, _ := sharesFixture(t)
	id := save(t, s, media())
	removeShare := func() {
		if _, err := n.st.Delete(n.stamp, records.ShareKey(id)); err != nil {
			t.Error(err)
		}
	}
	racing := workloadsService{node: &interleavingNode{fakeNode: n, between: removeShare}}
	_, err := racing.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "jellyfin", Source: fileSource(remoteFile(id))})
	wantCode(t, "Create as its share is removed", err, connect.CodeInvalidArgument, "no share has the ID")

	id = save(t, s, media())
	version := create(t, n.service(t), "jellyfin", "[Container]\nImage=docker.io/library/busybox:1.37\n")
	_, err = racing.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "jellyfin", Version: version, Source: fileSource(remoteFile(id))})
	wantCode(t, "Update as its share is removed", err, connect.CodeInvalidArgument, "no share has the ID")
}

func TestFieldsCarryRemote(t *testing.T) {
	_, s, _ := sharesFixture(t)
	id := save(t, s, media())
	w := newFakeNode(t).service(t)
	resp, err := w.FieldsFromFile(t.Context(), &pb.WorkloadsServiceFieldsFromFileRequest{File: remoteFile(id)})
	if err != nil {
		t.Fatal(err)
	}
	got := resp.GetFields().GetRemote()
	if len(got) != 1 || got[0].GetShareId() != id || got[0].GetSubfolder() != "Movies" || got[0].GetPath() != "/media" {
		t.Fatalf("FieldsFromFile's Remote folders = %v, want Movies at /media", got)
	}
	made, err := w.FileFromFields(t.Context(), &pb.WorkloadsServiceFileFromFieldsRequest{Fields: resp.GetFields()})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(made.GetFile(), "Remote="+id+"/Movies:/media\n") {
		t.Errorf("FileFromFields = %q, want the Remote line", made.GetFile())
	}
}

// The view shows the problems this node and its connected peers report with
// each share, named as the nodes are, in the Nodes list's order.
func TestViewShowsShareProblems(t *testing.T) {
	n, s, _ := sharesFixture(t)
	id := save(t, s, media())
	peer := uuid.New()
	n.addNode(t, n.id, "nuc-office", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, peer, "hub1", pb.NodeState_NODE_STATE_APPROVED)
	n.setReport(membership.Report{Shares: []membership.ShareProblem{{Share: id, Problem: "can't reach nas.example"}}})
	n.hear(peer, membership.Report{Shares: []membership.ShareProblem{{Share: id, Problem: "wrong user or password"}}})

	view, err := n.service(t).view()
	if err != nil {
		t.Fatal(err)
	}
	want := []*pb.ShareProblem{
		{NodeId: peer.String(), NodeName: "hub1", Problem: "wrong user or password"},
		{NodeId: n.id.String(), NodeName: "nuc-office", Problem: "can't reach nas.example"},
	}
	got := view.GetShares()[0].GetProblems()
	if !slices.EqualFunc(got, want, func(a, b *pb.ShareProblem) bool { return proto.Equal(a, b) }) {
		t.Errorf("problems %v, want %v", got, want)
	}
}
