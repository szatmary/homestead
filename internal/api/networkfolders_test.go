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
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// folderChecker stands in for the check of a share's folder on its node:
// it records each folder it checks, and answers with err.
type folderChecker struct {
	checked []string // node:path
	err     error
	during  func()   // run during each check, when set
	listing []string // the folders a listing names: media, when nil
}

func (fc *folderChecker) check(_ context.Context, node uuid.UUID, path string) error {
	fc.checked = append(fc.checked, node.String()+":"+path)
	if fc.during != nil {
		fc.during()
	}
	return fc.err
}

// sharesFixture is a NetworkFoldersService, the stand-in for its checks, and
// hub1, an approved member that folders may be on.
func sharesFixture(t *testing.T) (*fakeNode, networkFoldersService, *folderChecker, uuid.UUID) {
	t.Helper()
	n := newFakeNode(t)
	hub := uuid.New()
	n.addNode(t, hub, "hub1", pb.NodeState_NODE_STATE_APPROVED)
	checker := &folderChecker{}
	return n, networkFoldersService{node: n, checkFolder: checker.check, browseFolder: checker.browse}, checker, hub
}

// browse stands in for a node's listing of a folder: it records each
// folder listed, as check does, and answers with listing, or err.
func (fc *folderChecker) browse(_ context.Context, node uuid.UUID, path string) (*pb.NetworkFoldersServiceBrowseResponse, error) {
	fc.checked = append(fc.checked, node.String()+":"+path)
	if fc.err != nil {
		return nil, fc.err
	}
	listing := fc.listing
	if listing == nil {
		listing = []string{"media"}
	}
	resp := &pb.NetworkFoldersServiceBrowseResponse{}
	for _, name := range listing {
		resp.Folders = append(resp.Folders, &pb.BrowsedFolder{Name: name, CanOpen: true})
	}
	return resp, nil
}

// Of the folders a node lists, Browse leaves out each whose path Save's
// rule refuses: one that ends in a space, or has a control character in
// it.
func TestBrowseLeavesOutAFolderSaveRefuses(t *testing.T) {
	_, s, checker, hub := sharesFixture(t)
	checker.listing = []string{"films", "films ", "a\tb", "notes\u00a0"}
	resp, err := s.Browse(t.Context(), &pb.NetworkFoldersServiceBrowseRequest{NodeId: hub.String(), Path: "/srv"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range resp.GetFolders() {
		names = append(names, f.GetName())
	}
	if !slices.Equal(names, []string{"films"}) {
		t.Errorf("Browse lists %q, want only films", names)
	}
}

// Browse has the node list the folder; it refuses a path that breaks
// Save's rule as InvalidArgument, and a node that isn't an approved member
// as FailedPrecondition, naming it but never by ID, without asking one; and
// a node that doesn't answer is FailedPrecondition, in its words.
func TestBrowseAsksTheNode(t *testing.T) {
	n, s, checker, hub := sharesFixture(t)
	resp, err := s.Browse(t.Context(), &pb.NetworkFoldersServiceBrowseRequest{NodeId: hub.String(), Path: "/srv"})
	if err != nil || len(resp.GetFolders()) != 1 || resp.GetFolders()[0].GetName() != "media" {
		t.Fatalf("Browse = %v, %v; want the node's listing", resp, err)
	}
	pending, gone := uuid.New(), uuid.New()
	n.addNode(t, pending, "nuc-office", pb.NodeState_NODE_STATE_PENDING)
	n.removeNode(t, gone)
	for what, req := range map[string]*pb.NetworkFoldersServiceBrowseRequest{
		"a relative path":        {NodeId: hub.String(), Path: "srv"},
		"a path not clean":       {NodeId: hub.String(), Path: "/srv/../etc"},
		"a node that is no UUID": {NodeId: "hub1", Path: "/srv"},
	} {
		if _, err := s.Browse(t.Context(), req); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("Browse of %s = %v, want InvalidArgument", what, err)
		}
	}
	for id, want := range map[uuid.UUID]string{pending: "nuc-office isn't approved", gone: "that node left", uuid.New(): "no such node"} {
		_, err := s.Browse(t.Context(), &pb.NetworkFoldersServiceBrowseRequest{NodeId: id.String(), Path: "/srv"})
		if e, ok := errors.AsType[*connect.Error](err); !ok || e.Code() != connect.CodeFailedPrecondition || e.Message() != want {
			t.Errorf("Browse on a node that isn't a member = %v, want FailedPrecondition: %s", err, want)
		}
	}
	if want := []string{hub.String() + ":/srv"}; !slices.Equal(checker.checked, want) {
		t.Errorf("the nodes were asked of %v, want only %v", checker.checked, want)
	}
	checker.err = errors.New("hub1 is offline")
	_, err = s.Browse(t.Context(), &pb.NetworkFoldersServiceBrowseRequest{NodeId: hub.String(), Path: "/srv"})
	if e, ok := errors.AsType[*connect.Error](err); !ok || e.Code() != connect.CodeFailedPrecondition || e.Message() != "hub1 is offline" {
		t.Errorf("Browse with the node offline = %v, want FailedPrecondition: hub1 is offline", err)
	}
}

// media is share Media, the folder /srv/media on node.
func media(node uuid.UUID) *pb.NetworkFoldersServiceSaveRequest {
	return &pb.NetworkFoldersServiceSaveRequest{Name: "Media", NodeId: node.String(), Path: "/srv/media"}
}

func save(t *testing.T, s networkFoldersService, req *pb.NetworkFoldersServiceSaveRequest) string {
	t.Helper()
	resp, err := s.Save(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetId()
}

// storedShare returns the share record of id.
func (n *fakeNode) storedShare(t *testing.T, id string) records.Share {
	t.Helper()
	r, ok, err := n.st.Get(records.ShareKey(id))
	if err != nil || !ok {
		t.Fatalf("share %s: ok %v, %v", id, ok, err)
	}
	s, err := records.CheckedShare(r)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Save has the share's node check its folder, stores the share, and the
// view lists it, with its node's name.
func TestSaveAddsAShareOnceItsFolderIsChecked(t *testing.T) {
	n, s, checker, hub := sharesFixture(t)
	id := save(t, s, media(hub))
	if _, err := uuid.Parse(id); err != nil {
		t.Fatalf("Save's ID %q is no UUID: %v", id, err)
	}
	if want := []string{hub.String() + ":/srv/media"}; !slices.Equal(checker.checked, want) {
		t.Fatalf("checked %v, want %v", checker.checked, want)
	}
	if stored := n.storedShare(t, id); stored.Node() != hub || stored.GetName() != "Media" || stored.GetPath() != "/srv/media" {
		t.Errorf("stored %v, want Media, /srv/media on hub1", stored)
	}
	view, err := n.service(t).view()
	if err != nil {
		t.Fatal(err)
	}
	want := []*pb.NetworkFolder{{Id: id, Name: "Media", NodeId: hub.String(), NodeName: "hub1", Path: "/srv/media"}}
	if got := view.GetNetworkFolders(); !slices.EqualFunc(got, want, func(a, b *pb.NetworkFolder) bool { return proto.Equal(a, b) }) {
		t.Errorf("the view's shares = %v, want %v", got, want)
	}
}

func TestSaveRefusesABadShareWithoutCheckingIt(t *testing.T) {
	pending, gone := uuid.New(), uuid.New()
	invalid, refused := connect.CodeInvalidArgument, connect.CodeFailedPrecondition
	for name, c := range map[string]struct {
		change func(*pb.NetworkFoldersServiceSaveRequest)
		code   connect.Code
		want   string
	}{
		"no name":                   {func(r *pb.NetworkFoldersServiceSaveRequest) { r.Name = "" }, invalid, "the name is empty"},
		"a relative folder":         {func(r *pb.NetworkFoldersServiceSaveRequest) { r.Path = "srv/media" }, invalid, "the folder doesn't start with /"},
		"a folder that isn't clean": {func(r *pb.NetworkFoldersServiceSaveRequest) { r.Path = "/srv/media/" }, invalid, "write the folder as /srv/media"},
		"a node that is no UUID":    {func(r *pb.NetworkFoldersServiceSaveRequest) { r.NodeId = "hub1" }, invalid, "no node has the ID"},
		"a node that isn't one":     {func(r *pb.NetworkFoldersServiceSaveRequest) { r.NodeId = uuid.NewString() }, refused, "no such node"},
		"a node not yet approved":   {func(r *pb.NetworkFoldersServiceSaveRequest) { r.NodeId = pending.String() }, refused, "attic isn't approved"},
		"a node removed":            {func(r *pb.NetworkFoldersServiceSaveRequest) { r.NodeId = gone.String() }, refused, "that node left"},
	} {
		t.Run(name, func(t *testing.T) {
			n, s, checker, hub := sharesFixture(t)
			n.addNode(t, pending, "attic", pb.NodeState_NODE_STATE_PENDING)
			n.removeNode(t, gone)
			req := media(hub)
			c.change(req)
			_, err := s.Save(t.Context(), req)
			wantCode(t, "Save", err, c.code, c.want)
			if len(checker.checked) != 0 {
				t.Errorf("checked %v, want no check", checker.checked)
			}
			if got, err := records.Shares(n.st); err != nil || len(got) != 0 {
				t.Errorf("shares = %v, %v; want none", got, err)
			}
		})
	}
}

// A share whose folder fails its check is not saved, and the reason is the
// check's.
func TestSaveStopsWhenTheCheckFails(t *testing.T) {
	n, s, checker, hub := sharesFixture(t)
	checker.err = errors.New("no such folder on hub1")
	_, err := s.Save(t.Context(), media(hub))
	wantCode(t, "Save", err, connect.CodeFailedPrecondition, "no such folder on hub1")
	if got, err := records.Shares(n.st); err != nil || len(got) != 0 {
		t.Errorf("shares = %v, %v; want none", got, err)
	}
}

// No two shares have one name, in any case; a share keeps its own.
func TestSaveRefusesANameTaken(t *testing.T) {
	_, s, checker, hub := sharesFixture(t)
	id := save(t, s, media(hub))
	other := media(hub)
	other.Name = "MEDIA"
	_, err := s.Save(t.Context(), other)
	wantCode(t, "Save", err, connect.CodeAlreadyExists, "a network folder is already named Media")
	if len(checker.checked) != 1 {
		t.Errorf("checked %d times, want once: the name is checked first", len(checker.checked))
	}
	renamed := media(hub)
	renamed.Id, renamed.Name = id, "MEDIA"
	save(t, s, renamed)
}

// An edit may change a share's name, node and folder; the folder it names
// is checked on its node, and the share keeps its ID.
func TestSaveEditsAShare(t *testing.T) {
	n, s, checker, hub := sharesFixture(t)
	id := save(t, s, media(hub))
	edit := media(n.id)
	edit.Id, edit.Name, edit.Path = id, "Films", "/srv/films"
	if got := save(t, s, edit); got != id {
		t.Fatalf("Save of an edit = %s, want its ID %s", got, id)
	}
	if got, want := checker.checked[1], n.id.String()+":/srv/films"; got != want {
		t.Errorf("checked %s, want %s", got, want)
	}
	if stored := n.storedShare(t, id); stored.Node() != n.id || stored.GetName() != "Films" || stored.GetPath() != "/srv/films" {
		t.Errorf("stored %v, want Films, /srv/films on this node", stored)
	}
}

func TestSaveOfAnUnknownShareIsNotFound(t *testing.T) {
	_, s, _, hub := sharesFixture(t)
	edit := media(hub)
	edit.Id = uuid.NewString()
	_, err := s.Save(t.Context(), edit)
	wantCode(t, "Save", err, connect.CodeNotFound, "no network folder has the ID")
}

// A share removed while its folder is checked is not written back.
func TestSaveOfAShareRemovedDuringItsCheck(t *testing.T) {
	n, s, checker, hub := sharesFixture(t)
	id := save(t, s, media(hub))
	checker.during = func() {
		if _, err := n.st.Delete(n.stamp, records.ShareKey(id)); err != nil {
			t.Error(err)
		}
	}
	edit := media(hub)
	edit.Id, edit.Path = id, "/srv/films"
	_, err := s.Save(t.Context(), edit)
	wantCode(t, "Save", err, connect.CodeNotFound, "no network folder has the ID")
	if _, ok, err := n.st.Get(records.ShareKey(id)); ok || err != nil {
		t.Errorf("after the save, the share removed is there: %v, %v", ok, err)
	}
}

// A share whose node is removed while its folder is checked is not saved.
func TestSaveOfAShareWhoseNodeIsRemovedDuringItsCheck(t *testing.T) {
	n, s, checker, hub := sharesFixture(t)
	checker.during = func() { n.removeNode(t, hub) }
	_, err := s.Save(t.Context(), media(hub))
	wantCode(t, "Save", err, connect.CodeFailedPrecondition, "that node left")
	if got, err := records.Shares(n.st); err != nil || len(got) != 0 {
		t.Errorf("shares = %v, %v; want none", got, err)
	}
}

// An edit that keeps a share's node and folder doesn't check the folder
// again: a share is renamed while its node is offline.
func TestSaveChecksTheFolderOnlyWhenItChanges(t *testing.T) {
	n, s, checker, hub := sharesFixture(t)
	id := save(t, s, media(hub))
	checker.err = errors.New("hub1 is offline")
	renamed := media(hub)
	renamed.Id, renamed.Name = id, "Films"
	save(t, s, renamed)
	if len(checker.checked) != 1 {
		t.Errorf("checked %v, want the first save's check alone", checker.checked)
	}
	if stored := n.storedShare(t, id); stored.GetName() != "Films" {
		t.Errorf("stored %v, want it renamed Films", stored)
	}
	for what, change := range map[string]func(*pb.NetworkFoldersServiceSaveRequest){
		"folder": func(r *pb.NetworkFoldersServiceSaveRequest) { r.Path = "/srv/films" },
		"node":   func(r *pb.NetworkFoldersServiceSaveRequest) { r.NodeId = n.id.String() },
	} {
		moved := media(hub)
		moved.Id, moved.Name = id, "Films"
		change(moved)
		_, err := s.Save(t.Context(), moved)
		wantCode(t, "Save of another "+what, err, connect.CodeFailedPrecondition, "hub1 is offline")
	}
}

// Update changes what it is given and keeps the rest as it is when it is
// written, not as it was before a folder's check; and it holds the result to
// Save's rules.
func TestUpdateKeepsWhatItIsntGiven(t *testing.T) {
	n, s, checker, hub := sharesFixture(t)
	req := media(hub)
	req.ReadOnly = true
	id := save(t, s, req)
	update := func(req *pb.NetworkFoldersServiceUpdateRequest) (*pb.NetworkFolder, error) {
		req.Id = id
		resp, err := s.Update(t.Context(), req)
		return resp.GetNetworkFolder(), err
	}
	want := func(name, path string, readOnly bool) {
		t.Helper()
		if stored := n.storedShare(t, id); stored.GetName() != name || stored.GetPath() != path || stored.GetReadOnly() != readOnly || stored.Node() != hub {
			t.Errorf("stored %v, want %s, %s, read only %v", stored, name, path, readOnly)
		}
	}
	got, err := update(&pb.NetworkFoldersServiceUpdateRequest{Name: new("Films")})
	if err != nil || !proto.Equal(got, &pb.NetworkFolder{Id: id, Name: "Films", NodeId: hub.String(), NodeName: "hub1", Path: "/srv/media", ReadOnly: true}) {
		t.Errorf("Update = %v, %v", got, err)
	}
	want("Films", "/srv/media", true)
	if len(checker.checked) != 1 {
		t.Errorf("checked %v, want no check of a folder that stays", checker.checked)
	}

	// Another change comes as the new folder is checked: both hold, and the
	// folder is checked once.
	checker.during = func() {
		checker.during = nil
		if _, err := update(&pb.NetworkFoldersServiceUpdateRequest{ReadOnly: new(false), Name: new("Shows")}); err != nil {
			t.Error(err)
		}
	}
	if _, err := update(&pb.NetworkFoldersServiceUpdateRequest{Path: new("/srv/films")}); err != nil {
		t.Fatal(err)
	}
	want("Shows", "/srv/films", false)
	if len(checker.checked) != 2 {
		t.Errorf("checked %v, want the new folder once", checker.checked)
	}

	other := media(hub)
	other.Name = "Music"
	save(t, s, other)
	for _, c := range []struct {
		req  *pb.NetworkFoldersServiceUpdateRequest
		code connect.Code
		want string
	}{
		{&pb.NetworkFoldersServiceUpdateRequest{}, connect.CodeInvalidArgument, "nothing to change is given"},
		{&pb.NetworkFoldersServiceUpdateRequest{Name: new("")}, connect.CodeInvalidArgument, "the name is empty"},
		{&pb.NetworkFoldersServiceUpdateRequest{Name: new("music")}, connect.CodeAlreadyExists, "a network folder is already named Music"},
		{&pb.NetworkFoldersServiceUpdateRequest{NodeId: new(uuid.NewString())}, connect.CodeFailedPrecondition, "no such node"},
	} {
		_, err := update(c.req)
		wantCode(t, "Update", err, c.code, c.want)
	}
	_, err = s.Update(t.Context(), &pb.NetworkFoldersServiceUpdateRequest{Id: uuid.NewString(), Name: new("X")})
	wantCode(t, "Update", err, connect.CodeNotFound, "no network folder has the ID")
	want("Shows", "/srv/films", false)
}

// A name that another folder takes while a folder is checked is refused.
func TestSaveRefusesANameTakenDuringItsCheck(t *testing.T) {
	n, s, checker, hub := sharesFixture(t)
	checker.during = func() {
		checker.during = nil
		save(t, s, media(hub))
	}
	_, err := s.Save(t.Context(), media(hub))
	wantCode(t, "Save", err, connect.CodeAlreadyExists, "a network folder is already named Media")
	if got, err := records.Shares(n.st); err != nil || len(got) != 1 {
		t.Errorf("shares = %v, %v; want the first alone", got, err)
	}
}

// A folder that moves to another node while its new path is checked has that
// path checked there too.
func TestUpdateChecksThePathOnTheNodeItMovedTo(t *testing.T) {
	n, s, checker, hub := sharesFixture(t)
	id := save(t, s, media(hub))
	checker.during = func() {
		checker.during = nil
		if _, err := s.Update(t.Context(), &pb.NetworkFoldersServiceUpdateRequest{Id: id, NodeId: new(n.id.String())}); err != nil {
			t.Error(err)
		}
	}
	if _, err := s.Update(t.Context(), &pb.NetworkFoldersServiceUpdateRequest{Id: id, Path: new("/srv/films")}); err != nil {
		t.Fatal(err)
	}
	if want := []string{hub.String() + ":/srv/media", hub.String() + ":/srv/films", n.id.String() + ":/srv/media", n.id.String() + ":/srv/films"}; !slices.Equal(checker.checked, want) {
		t.Errorf("checked %v, want %v", checker.checked, want)
	}
	if stored := n.storedShare(t, id); stored.Node() != n.id || stored.GetPath() != "/srv/films" {
		t.Errorf("stored %v, want /srv/films on this node", stored)
	}
}

// A read-only share's folder is checked as any share's; the share is
// stored read only, and the view says so.
func TestSaveStoresAReadOnlyShare(t *testing.T) {
	n, s, checker, hub := sharesFixture(t)
	req := media(hub)
	req.ReadOnly = true
	id := save(t, s, req)
	if want := []string{hub.String() + ":/srv/media"}; !slices.Equal(checker.checked, want) {
		t.Errorf("checked %v, want %v", checker.checked, want)
	}
	if stored := n.storedShare(t, id); !stored.GetReadOnly() {
		t.Errorf("stored %v, want it read only", stored)
	}
	view, err := n.service(t).view()
	if err != nil {
		t.Fatal(err)
	}
	if got := view.GetNetworkFolders(); len(got) != 1 || !got[0].GetReadOnly() {
		t.Errorf("the view's shares = %v, want Media, read only", got)
	}
}

// Making a read-only share writable, or a writable one read only, keeps its
// node and folder, and checks nothing: whether Homestead can write in the
// folder is no reason to refuse the share, which waits for `sudo homestead
// fix` instead.
func TestSaveDoesntCheckAShareMadeWritable(t *testing.T) {
	n, s, checker, hub := sharesFixture(t)
	req := media(hub)
	req.ReadOnly = true
	id := save(t, s, req)
	checker.err = errors.New("hub1 is offline")
	writable := media(hub)
	writable.Id = id
	save(t, s, writable)
	if stored := n.storedShare(t, id); stored.GetReadOnly() {
		t.Errorf("stored %v, want it writable", stored)
	}
	readOnly := media(hub)
	readOnly.Id, readOnly.ReadOnly = id, true
	save(t, s, readOnly)
	if len(checker.checked) != 1 {
		t.Errorf("checked %v, want no check but the first", checker.checked)
	}
}

// A share whose node was removed shows so in the view.
func TestTheViewShowsAShareWhoseNodeWasRemoved(t *testing.T) {
	n, s, _, hub := sharesFixture(t)
	id := save(t, s, media(hub))
	n.removeNode(t, hub)
	view, err := n.service(t).view()
	if err != nil {
		t.Fatal(err)
	}
	want := []*pb.NetworkFolder{{Id: id, Name: "Media", NodeId: hub.String(), NodeRemoved: true, Path: "/srv/media"}}
	if got := view.GetNetworkFolders(); !slices.EqualFunc(got, want, func(a, b *pb.NetworkFolder) bool { return proto.Equal(a, b) }) {
		t.Errorf("the view's shares = %v, want %v", got, want)
	}
}

func TestRemoveRemovesAShare(t *testing.T) {
	n, s, _, hub := sharesFixture(t)
	id := save(t, s, media(hub))
	if _, err := s.Remove(t.Context(), &pb.NetworkFoldersServiceRemoveRequest{Id: id}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := n.st.Get(store.Key{Kind: store.KindShare, ID: id}); ok || err != nil {
		t.Errorf("after Remove, the share is there: %v, %v", ok, err)
	}
	_, err := s.Remove(t.Context(), &pb.NetworkFoldersServiceRemoveRequest{Id: id})
	wantCode(t, "Remove", err, connect.CodeNotFound, "no network folder has the ID")
}

// remoteFile is a container with a Network folder of the share id at /media.
func remoteFile(id string) string {
	return "[Homestead]\nNetworkFolder=" + id + ":/media\n\n[Container]\nImage=docker.io/library/busybox:1.37\n"
}

// A container names a share that exists, which the view says it uses; a
// share in use is not removed, and one no longer used is.
func TestSharesInUse(t *testing.T) {
	n, s, _, hub := sharesFixture(t)
	id := save(t, s, media(hub))
	w := n.service(t)
	_, err := w.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "mediaserver", Source: fileSource(remoteFile(uuid.NewString()))})
	wantCode(t, "Create naming no share", err, connect.CodeInvalidArgument, "no network folder has the ID")
	create(t, w, "mediaserver", remoteFile(id))
	create(t, w, "tvserver", remoteFile(id))
	view, err := w.view()
	if err != nil {
		t.Fatal(err)
	}
	if got := view.GetNetworkFolders()[0].GetUsedBy(); len(got) != 2 || got[0] != "mediaserver" || got[1] != "tvserver" {
		t.Errorf("used by %q, want mediaserver and tvserver", got)
	}
	_, err = s.Remove(t.Context(), &pb.NetworkFoldersServiceRemoveRequest{Id: id})
	wantCode(t, "Remove", err, connect.CodeFailedPrecondition, "used by mediaserver, tvserver")
	for _, name := range []string{"mediaserver", "tvserver"} {
		if _, err := w.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Remove(t.Context(), &pb.NetworkFoldersServiceRemoveRequest{Id: id}); err != nil {
		t.Errorf("Remove once no container uses it = %v", err)
	}
}

// A share removed between a save's read and its write isn't named: the
// check that the share exists is made with the write, under the node's
// write lock, as Remove checks that no container uses it.
func TestSaveChecksTheShareWithTheWrite(t *testing.T) {
	n, s, _, hub := sharesFixture(t)
	id := save(t, s, media(hub))
	removeShare := func() {
		if _, err := n.st.Delete(n.stamp, records.ShareKey(id)); err != nil {
			t.Error(err)
		}
	}
	racing := workloadsService{node: &interleavingNode{fakeNode: n, between: removeShare}}
	_, err := racing.Create(t.Context(), &pb.WorkloadsServiceCreateRequest{Name: "mediaserver", Source: fileSource(remoteFile(id))})
	wantCode(t, "Create as its share is removed", err, connect.CodeInvalidArgument, "no network folder has the ID")

	id = save(t, s, media(hub))
	version := create(t, n.service(t), "mediaserver", "[Container]\nImage=docker.io/library/busybox:1.37\n")
	_, err = racing.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "mediaserver", Version: version, Source: fileSource(remoteFile(id))})
	wantCode(t, "Update as its share is removed", err, connect.CodeInvalidArgument, "no network folder has the ID")
}

// The fields carry a Network folder, read-only or not, both ways.
func TestFieldsCarryNetwork(t *testing.T) {
	_, s, _, hub := sharesFixture(t)
	id := save(t, s, media(hub))
	w := newFakeNode(t).service(t)
	for _, readOnly := range []bool{false, true} {
		line := "NetworkFolder=" + id + ":/media"
		if readOnly {
			line += ":ro"
		}
		file := "[Homestead]\n" + line + "\n\n[Container]\nImage=docker.io/library/busybox:1.37\n"
		resp, err := w.FieldsFromFile(t.Context(), &pb.WorkloadsServiceFieldsFromFileRequest{File: file})
		if err != nil {
			t.Fatal(err)
		}
		got := resp.GetFields().GetNetwork()
		if len(got) != 1 || got[0].GetNetworkFolderId() != id || got[0].GetPath() != "/media" || got[0].GetReadOnly() != readOnly {
			t.Fatalf("FieldsFromFile's Network folders of %s = %v, want the share at /media, read-only %v", line, got, readOnly)
		}
		made, err := w.FileFromFields(t.Context(), &pb.WorkloadsServiceFileFromFieldsRequest{Fields: resp.GetFields()})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(made.GetFile(), line+"\n") {
			t.Errorf("FileFromFields = %q, want the line %s", made.GetFile(), line)
		}
	}
}

// The view shows the problems this node and its connected peers report with
// each share, named as the nodes are, in the Nodes list's order.
func TestViewShowsShareProblems(t *testing.T) {
	n, s, _, hub := sharesFixture(t)
	id := save(t, s, media(hub))
	peer := uuid.New()
	n.addNode(t, n.id, "nuc-office", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, peer, "attic", pb.NodeState_NODE_STATE_APPROVED)
	n.setReport(membership.Report{Shares: []membership.ShareProblem{{Share: id, Problem: "hub1 is offline"}}})
	n.hear(peer, membership.Report{Shares: []membership.ShareProblem{{Share: id, Problem: "lost the connection to hub1"}}})

	view, err := n.service(t).view()
	if err != nil {
		t.Fatal(err)
	}
	want := []*pb.NetworkFolderProblem{
		{NodeId: peer.String(), NodeName: "attic", Problem: "lost the connection to hub1"},
		{NodeId: n.id.String(), NodeName: "nuc-office", Problem: "hub1 is offline"},
	}
	got := view.GetNetworkFolders()[0].GetProblems()
	if !slices.EqualFunc(got, want, func(a, b *pb.NetworkFolderProblem) bool { return proto.Equal(a, b) }) {
		t.Errorf("problems %v, want %v", got, want)
	}
}
