package records

import (
	"os"
	"strings"
	"testing"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/store/storetest"
)

// helloFile is examples/hello.container, a valid every-node definition.
func helloFile(t *testing.T) []byte {
	t.Helper()
	file, err := os.ReadFile("../../examples/hello.container")
	if err != nil {
		t.Fatal(err)
	}
	return file
}

func workloadRecord(t *testing.T, id string, w *pb.WorkloadRecord) store.Record {
	t.Helper()
	return store.Record{Key: store.Key{Kind: store.KindWorkload, ID: id}, Value: encode(t, w)}
}

func TestCheckWorkload(t *testing.T) {
	hello := helloFile(t)
	good := func() *pb.WorkloadRecord {
		return &pb.WorkloadRecord{Kind: WorkloadKindContainer, File: hello, Placement: pb.WorkloadPlacement_WORKLOAD_PLACEMENT_EVERY_NODE}
	}
	withKind := good()
	withKind.Kind = "quadlet"
	unplaced := good()
	unplaced.Placement = pb.WorkloadPlacement_WORKLOAD_PLACEMENT_UNSPECIFIED
	noImage := good()
	noImage.File = []byte("[Homestead]\nPlacement=every-node\n\n[Container]\nExec=true\n")
	huge := good()
	huge.File = append(append([]byte{}, hello...), []byte(strings.Repeat("#", 65<<10))...)

	runCheckCases(t, map[string]checkCase{
		"the hello container":      {r: workloadRecord(t, "hello", good())},
		"a deleted workload":       {r: store.Record{Key: store.Key{Kind: store.KindWorkload, ID: "hello"}, Deleted: true}},
		"a kind of quadlet":        {r: workloadRecord(t, "hello", withKind), wantErr: `"quadlet"`},
		"an id in capitals":        {r: workloadRecord(t, "Hello", good()), wantErr: "Hello"},
		"the reserved id new":      {r: workloadRecord(t, "new", good()), wantErr: "new"},
		"no placement":             {r: workloadRecord(t, "hello", unplaced), wantErr: "placement"},
		"a file without Image=":    {r: workloadRecord(t, "hello", noImage), wantErr: "Image="},
		"a file over the limit":    {r: workloadRecord(t, "hello", huge), wantErr: "bytes encoded"},
		"a value that won't parse": {r: store.Record{Key: store.Key{Kind: store.KindWorkload, ID: "hello"}, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode workload record"},
	})
}

func TestWorkloadsSortedAndLive(t *testing.T) {
	f := storetest.New(t)
	rec := &pb.WorkloadRecord{Kind: WorkloadKindContainer, File: helloFile(t), Placement: pb.WorkloadPlacement_WORKLOAD_PLACEMENT_EVERY_NODE}
	for _, name := range []string{"zeta", "alpha", "gone"} {
		f.Put(t, store.Key{Kind: store.KindWorkload, ID: name}, rec)
	}
	if _, err := f.Store.Delete(f.Clock, store.Key{Kind: store.KindWorkload, ID: "gone"}); err != nil {
		t.Fatal(err)
	}

	got, err := Workloads(f.Store)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "alpha" || got[1].Name != "zeta" {
		t.Fatalf("Workloads = %v, want alpha, zeta", got)
	}
	for _, w := range got {
		stored, ok, err := f.Store.Get(store.Key{Kind: store.KindWorkload, ID: w.Name})
		if err != nil || !ok || w.Stamp != stored.Stamp || w.Rec.GetKind() != WorkloadKindContainer {
			t.Fatalf("workload %s = %+v, stored %+v, %v, %v", w.Name, w, stored, ok, err)
		}
	}

	one, ok, err := WorkloadNamed(f.Store, "zeta")
	if err != nil || !ok || one.Name != "zeta" {
		t.Fatalf("WorkloadNamed(zeta) = %+v, %v, %v", one, ok, err)
	}
	for _, name := range []string{"gone", "missing"} {
		if _, ok, err := WorkloadNamed(f.Store, name); ok || err != nil {
			t.Fatalf("WorkloadNamed(%s) = %v, %v, want none", name, ok, err)
		}
	}
}
