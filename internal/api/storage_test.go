package api

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// erased returns the marks of the folders to delete, each as
// "<container>@<seconds since start>".
func (n *fakeNode) erased(t *testing.T) []string {
	t.Helper()
	marks, err := records.Erased(n.st)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range marks {
		out = append(out, fmt.Sprintf("%s@%d", m.Name, int(m.Created.Sub(start).Seconds())))
	}
	return out
}

// localFile is a container with Local folders at paths.
func localFile(paths ...string) string {
	var b strings.Builder
	b.WriteString("[Homestead]\n")
	for _, p := range paths {
		b.WriteString("LocalFolder=" + p + "\n")
	}
	b.WriteString("\n[Container]\nImage=docker.io/library/busybox:1.37\n")
	return b.String()
}

// Remove leaves a container's folders, unless asked to delete them: then it
// marks those of the container's creation for deletion on every node,
// whatever the file names, as an earlier file may have named others. A
// container made again under the name is a creation of its own: the mark
// stays, and names only the old one.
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
	n.clk.Advance(time.Second)
	create(t, s, "plain", string(whoami))
	for _, name := range []string{"db", "plain"} {
		if _, err := s.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: name, DeleteData: true}); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := n.erased(t), []string{"db@0", "plain@1"}; !slices.Equal(got, want) {
		t.Fatalf("after Remove with delete_data, marked %q; want %q", got, want)
	}
	n.clk.Advance(time.Second)
	create(t, s, "db", localFile("/data"))
	if got, want := n.erased(t), []string{"db@0", "plain@1"}; !slices.Equal(got, want) {
		t.Errorf("after db is made again, marked %q; want %q", got, want)
	}
	if _, err := s.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "db", DeleteData: true}); err != nil {
		t.Fatal(err)
	}
	if got, want := n.erased(t), []string{"db@0", "db@2", "plain@1"}; !slices.Equal(got, want) {
		t.Errorf("after db is removed again with delete_data, marked %q; want %q", got, want)
	}
}

// The mark of a Remove with delete_data is taken back if the container can't
// be removed: here it was made again, under its name, after Remove read it.
func TestRemoveTakesBackItsMarkIfItFails(t *testing.T) {
	n := newFakeNode(t)
	create(t, n.service(t), "db", localFile("/data"))
	again := func() {
		n.clk.Advance(time.Second)
		value, err := records.WorkloadValue("db", []byte(localFile("/data")), n.clk.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := n.st.Put(n.stamp, store.Key{Kind: store.KindWorkload, ID: "db"}, value, false); err != nil {
			t.Fatal(err)
		}
	}
	racing := workloadsService{node: &interleavingNode{fakeNode: n, between: again}}
	_, err := racing.Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "db", DeleteData: true})
	wantCode(t, "Remove of a container made again meanwhile", err, connect.CodeAborted, "changed since you opened it")
	if got := n.erased(t); len(got) != 0 {
		t.Errorf("after the Remove failed, marked %q; want none", got)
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
	if got := made.GetFile(); !strings.Contains(got, "LocalFolder=/data\nLocalFolder=/data/db\n") {
		t.Errorf("FileFromFields = %q, want the Local lines", got)
	}
}
