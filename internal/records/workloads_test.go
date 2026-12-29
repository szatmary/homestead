package records

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/szatmary/homestead/examples"
	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/store/storetest"
)

// created is the time the records of these tests were created.
var created = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

func workloadRecord(t *testing.T, id string, w *pb.WorkloadRecord) store.Record {
	t.Helper()
	return store.Record{Key: store.Key{Kind: store.KindWorkload, ID: id}, Value: encode(t, w)}
}

func TestCheckWorkload(t *testing.T) {
	hello := examples.Hello()
	good := func() *pb.WorkloadRecord {
		return &pb.WorkloadRecord{Kind: WorkloadKindContainer, File: hello, Created: timestamppb.New(created)}
	}
	withKind := good()
	withKind.Kind = "quadlet"
	undated := good()
	undated.Created = nil
	noImage := good()
	noImage.File = []byte("[Homestead]\nCopies=all\n\n[Container]\nExec=true\n")
	oldKey := good()
	oldKey.File = []byte("[Homestead]\nPlacement=every-node\n\n[Container]\nImage=docker.io/library/busybox:1.37\n")
	huge := good()
	huge.File = append(append([]byte{}, hello...), []byte(strings.Repeat("#", 65<<10))...)

	pinned := func(p *pb.ImagePin) *pb.WorkloadRecord {
		w := good()
		w.Pin = p
		return w
	}
	const image = "docker.io/library/busybox:1.37"

	runCheckCases(t, map[string]checkCase{
		"a pin":                     {r: workloadRecord(t, "hello", pinned(&pb.ImagePin{Image: image, Digest: "sha256:ab", Previous: "sha256:cd"}))},
		"a pin with none before":    {r: workloadRecord(t, "hello", pinned(&pb.ImagePin{Image: image, Digest: "sha256:ab"}))},
		"a pin with no digest":      {r: workloadRecord(t, "hello", pinned(&pb.ImagePin{Image: image})), wantErr: "its pin"},
		"a pin with no image":       {r: workloadRecord(t, "hello", pinned(&pb.ImagePin{Digest: "sha256:ab"})), wantErr: "its pin"},
		"a pin with a bad previous": {r: workloadRecord(t, "hello", pinned(&pb.ImagePin{Image: image, Digest: "sha256:ab", Previous: "1.36"})), wantErr: "previous"},
		"the hello container":       {r: workloadRecord(t, "hello", good())},
		"a deleted workload":        {r: store.Record{Key: store.Key{Kind: store.KindWorkload, ID: "hello"}, Deleted: true}},
		"a kind of quadlet":         {r: workloadRecord(t, "hello", withKind), wantErr: `"quadlet"`},
		"an id in capitals":         {r: workloadRecord(t, "Hello", good()), wantErr: "Hello"},
		"no created time":           {r: workloadRecord(t, "hello", undated), wantErr: "created"},
		"Placement= in the file":    {r: workloadRecord(t, "hello", oldKey), wantErr: "Copies="},
		"a file without Image=":     {r: workloadRecord(t, "hello", noImage), wantErr: "Image="},
		"a file over the limit":     {r: workloadRecord(t, "hello", huge), wantErr: "bytes encoded"},
		"a value that won't parse":  {r: store.Record{Key: store.Key{Kind: store.KindWorkload, ID: "hello"}, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode workload record"},
	})
}

// WorkloadValue is the value of a record that passes Check, with the time it
// was created; a file that breaks a rule is the error of quadlet.Check, as it
// is.
func TestWorkloadValue(t *testing.T) {
	value, err := WorkloadValue("hello", examples.Hello(), created)
	if err != nil {
		t.Fatal(err)
	}
	want := &pb.WorkloadRecord{Kind: WorkloadKindContainer, File: examples.Hello(), Created: timestamppb.New(created)}
	got := &pb.WorkloadRecord{}
	if err := proto.Unmarshal(value, got); err != nil || !proto.Equal(got, want) {
		t.Fatalf("WorkloadValue = %v, %v; want %v", got, err, want)
	}
	if err := Check(store.Record{Key: store.Key{Kind: store.KindWorkload, ID: "hello"}, Value: value}); err != nil {
		t.Errorf("Check refuses WorkloadValue's value: %v", err)
	}

	_, err = WorkloadValue("hello", []byte("[Container]\nExec=true\n"), created)
	if _, ok := errors.AsType[quadlet.Problems](err); !ok || strings.HasPrefix(err.Error(), "its file") {
		t.Errorf("WorkloadValue of a file with no Image= = %v, want the Problems of quadlet.Check, as they are", err)
	}
}

func TestWorkloadsSortedAndLive(t *testing.T) {
	f := storetest.New(t)
	rec := &pb.WorkloadRecord{Kind: WorkloadKindContainer, File: examples.Hello(), Created: timestamppb.New(created)}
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

// CheckedWorkload returns the image and placement of the record's file and
// the time the record says it was created.
func TestWorkloadRecordCreated(t *testing.T) {
	file := []byte("[Homestead]\nCopies=2\nFailover=stay\n[Container]\nImage=docker.io/library/busybox:1.37\n")
	value, err := WorkloadValue("web", file, created)
	if err != nil {
		t.Fatal(err)
	}
	rec := &pb.WorkloadRecord{}
	if err := proto.Unmarshal(value, rec); err != nil || !rec.GetCreated().AsTime().Equal(created) {
		t.Fatalf("the encoded record = %v, %v; want created %v", rec, err, created)
	}
	w, err := CheckedWorkload(store.Record{Key: store.Key{Kind: store.KindWorkload, ID: "web"}, Value: value})
	if err != nil {
		t.Fatal(err)
	}
	if want := (quadlet.Placement{Copies: 2, Failover: quadlet.FailoverStay}); !reflect.DeepEqual(w.Placement, want) || !w.Created.Equal(created) {
		t.Errorf("CheckedWorkload = placement %+v, created %v; want %+v, %v", w.Placement, w.Created, want, created)
	}
	if want := "docker.io/library/busybox:1.37"; w.Image != want {
		t.Errorf("CheckedWorkload = image %q, want %q", w.Image, want)
	}
}

// CheckedWorkload gives the secrets the record's file names, in file order.
func TestWorkloadSecrets(t *testing.T) {
	file := []byte("[Container]\nImage=docker.io/library/busybox:1.37\nSecret=mediaserver/CLAIM_TOKEN,type=env,target=CLAIM_TOKEN\nSecret=shared,target=DB_PASSWORD,type=env\n")
	value, err := WorkloadValue("mediaserver", file, created)
	if err != nil {
		t.Fatal(err)
	}
	w, err := CheckedWorkload(store.Record{Key: store.Key{Kind: store.KindWorkload, ID: "mediaserver"}, Value: value})
	if err != nil {
		t.Fatal(err)
	}
	want := []quadlet.SecretUse{{Name: "mediaserver/CLAIM_TOKEN", Type: quadlet.SecretEnv, Target: "CLAIM_TOKEN"}, {Name: "shared", Type: quadlet.SecretEnv, Target: "DB_PASSWORD"}}
	if !reflect.DeepEqual(w.Secrets, want) {
		t.Errorf("CheckedWorkload = secrets %+v, want %+v", w.Secrets, want)
	}
}

// The allowlist is applied as a definition is saved, not by Check: a record
// stored before it, or arriving from another node, stays valid.
func TestStoredRefusedDefinitionStillChecks(t *testing.T) {
	file := []byte("[Container]\nImage=r.io/x\n\n[Quadlet]\nX=y\n")
	if _, err := CheckedWorkload(workloadRecord(t, "hello", &pb.WorkloadRecord{Kind: WorkloadKindContainer, File: file, Created: timestamppb.New(created)})); err != nil {
		t.Errorf("CheckedWorkload = %v, want the record accepted", err)
	}
	if err := quadlet.Allow(file, "/var/lib/homestead"); err == nil {
		t.Error("quadlet.Allow = nil, want [Quadlet] refused")
	}
}

// A container runs the image its pin names, and can go back to the one
// before, only while the pin is of the image its file names.
func TestRunImage(t *testing.T) {
	const image = "registry.example.com/team/app:latest"
	for name, tc := range map[string]struct {
		pin           *pb.ImagePin
		run, previous string
	}{
		"no pin":           {nil, image, ""},
		"a pin":            {&pb.ImagePin{Image: image, Digest: "sha256:ab", Previous: "sha256:cd"}, "registry.example.com/team/app@sha256:ab", "registry.example.com/team/app@sha256:cd"},
		"none before":      {&pb.ImagePin{Image: image, Digest: "sha256:ab"}, "registry.example.com/team/app@sha256:ab", ""},
		"of another image": {&pb.ImagePin{Image: "registry.example.com/team/app:1", Digest: "sha256:ab", Previous: "sha256:cd"}, image, ""},
	} {
		w, err := CheckedWorkload(workloadRecord(t, "app1", &pb.WorkloadRecord{Kind: WorkloadKindContainer, File: []byte("[Container]\nImage=" + image + "\n"), Created: timestamppb.New(created), Pin: tc.pin}))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := w.RunImage(); got != tc.run {
			t.Errorf("%s: RunImage = %q, want %q", name, got, tc.run)
		}
		if got := w.PreviousImage(); got != tc.previous {
			t.Errorf("%s: PreviousImage = %q, want %q", name, got, tc.previous)
		}
	}
}

// A new definition keeps the pin while it names the same image, and drops it
// with any other, so that naming the first again starts with no pin.
func TestWithFilePin(t *testing.T) {
	const image = "registry.example.com/team/app:latest"
	pin := &pb.ImagePin{Image: image, Digest: "sha256:ab"}
	w, err := CheckedWorkload(workloadRecord(t, "app1", &pb.WorkloadRecord{Kind: WorkloadKindContainer, File: []byte("[Container]\nImage=" + image + "\n"), Created: timestamppb.New(created), Pin: pin}))
	if err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]*pb.ImagePin{
		"[Container]\nImage=" + image + "\nExec=true\n":        pin,
		"[Container]\nImage=registry.example.com/team/app:2\n": nil,
	} {
		value, err := w.WithFile([]byte(file))
		if err != nil {
			t.Fatal(err)
		}
		got := &pb.WorkloadRecord{}
		if err := proto.Unmarshal(value, got); err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(got.GetPin(), want) {
			t.Errorf("WithFile of %q leaves the pin %v, want %v", file, got.GetPin(), want)
		}
	}
}
