package api

import (
	"strings"
	"testing"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
)

// erased returns the containers whose folders are marked for deletion.
func (n *fakeNode) erased(t *testing.T) []string {
	t.Helper()
	names, err := records.Erased(n.st)
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// localFile is a container with Local folders at paths.
func localFile(paths ...string) string {
	var b strings.Builder
	b.WriteString("[Homestead]\n")
	for _, p := range paths {
		b.WriteString("Local=" + p + "\n")
	}
	b.WriteString("\n[Container]\nImage=docker.io/library/busybox:1.37\n")
	return b.String()
}

// Remove leaves a container's folders, unless asked to delete them: then it
// marks them for deletion on every node, whatever the file names, as an
// earlier file may have named others. Creating a container of the name calls
// the deletion off.
func TestRemoveMarksFoldersForDeletion(t *testing.T) {
	n := newFakeNode(t)
	s := n.service(t)
	create(t, s, "db", localFile("/data"))
	create(t, s, "plain", string(whoami))
	if _, err := s.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "plain"}); err != nil {
		t.Fatal(err)
	}
	if got := n.erased(t); len(got) != 0 {
		t.Fatalf("after Remove without delete_data, marked %q; want none", got)
	}
	if _, err := s.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "db", DeleteData: true}); err != nil {
		t.Fatal(err)
	}
	create(t, s, "plain", string(whoami))
	if _, err := s.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "plain", DeleteData: true}); err != nil {
		t.Fatal(err)
	}
	if got := n.erased(t); len(got) != 2 || got[0] != "db" || got[1] != "plain" {
		t.Fatalf("after Remove with delete_data, marked %q; want db and plain", got)
	}
	create(t, s, "db", localFile("/data"))
	if got := n.erased(t); len(got) != 1 || got[0] != "plain" {
		t.Errorf("after db is created again, marked %q; want plain alone", got)
	}
}

func TestFieldsCarryLocal(t *testing.T) {
	s := newFakeNode(t).service(t)
	resp, err := s.FieldsFromFile(t.Context(), &pb.WorkloadsServiceFieldsFromFileRequest{File: localFile("/data", "/data/db")})
	if err != nil {
		t.Fatal(err)
	}
	f := resp.GetFields()
	if got := f.GetLocal(); len(got) != 2 || got[0] != "/data" || got[1] != "/data/db" {
		t.Fatalf("FieldsFromFile fields = %v, want the Local paths of the file", f)
	}
	made, err := s.FileFromFields(t.Context(), &pb.WorkloadsServiceFileFromFieldsRequest{Fields: f})
	if err != nil {
		t.Fatal(err)
	}
	if got := made.GetFile(); !strings.Contains(got, "Local=/data\nLocal=/data/db\n") {
		t.Errorf("FileFromFields = %q, want the Local lines", got)
	}
}
