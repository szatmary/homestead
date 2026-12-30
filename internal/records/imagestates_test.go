package records

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/store/storetest"
)

func TestCheckImageState(t *testing.T) {
	const image, updated = "registry.example.com/team/app:latest", "registry.example.com/team/app@sha256:ab"
	downloading := &pb.ImageChange{State: pb.ImageChange_STATE_DOWNLOADING}
	// with is a record that passes, changed by change.
	with := func(change func(*pb.ImageStateRecord)) store.Record {
		rec := &pb.ImageStateRecord{Created: timestamppb.New(time.Unix(1, 0)), Image: image, Change: downloading, Downloads: updated, Check: &pb.ImageCheck{State: pb.ImageCheck_STATE_CURRENT}}
		change(rec)
		return store.Record{Key: store.Key{Kind: store.KindImageState, ID: "app1"}, Value: encode(t, rec)}
	}
	capitals := with(func(*pb.ImageStateRecord) {})
	capitals.Key.ID = "App1"
	runCheckCases(t, map[string]checkCase{
		"a download and a check": {r: with(func(*pb.ImageStateRecord) {})},
		"a failure": {r: with(func(rec *pb.ImageStateRecord) {
			rec.Change, rec.Downloads = &pb.ImageChange{State: pb.ImageChange_STATE_FAILED, Error: "no space left"}, ""
		})},
		"a check alone":             {r: with(func(rec *pb.ImageStateRecord) { rec.Change, rec.Downloads = nil, "" })},
		"a deleted one":             {r: store.Record{Key: store.Key{Kind: store.KindImageState, ID: "app1"}, Deleted: true}},
		"a bad name":                {r: capitals, wantErr: "App1"},
		"no created":                {r: with(func(rec *pb.ImageStateRecord) { rec.Created = nil }), wantErr: "created time"},
		"no image":                  {r: with(func(rec *pb.ImageStateRecord) { rec.Image = "" }), wantErr: "names no image"},
		"a download by a tag":       {r: with(func(rec *pb.ImageStateRecord) { rec.Downloads = image }), wantErr: "names no digest"},
		"a download with no change": {r: with(func(rec *pb.ImageStateRecord) { rec.Change = nil }), wantErr: "isn't DOWNLOADING"},
		"a failure with no reason": {r: with(func(rec *pb.ImageStateRecord) {
			rec.Change, rec.Downloads = &pb.ImageChange{State: pb.ImageChange_STATE_FAILED}, ""
		}), wantErr: "doesn't say why"},
		"a change with no state":   {r: with(func(rec *pb.ImageStateRecord) { rec.Change, rec.Downloads = &pb.ImageChange{}, "" }), wantErr: "its change is"},
		"a check with no state":    {r: with(func(rec *pb.ImageStateRecord) { rec.Check = &pb.ImageCheck{} }), wantErr: "its check has no state"},
		"a value that won't parse": {r: store.Record{Key: store.Key{Kind: store.KindImageState, ID: "app1"}, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode image-state record"},
	})
}

// An image state counts for the container it was written for alone, while its
// file names the same image; one that says nothing is written as a deletion.
func TestImageStateOf(t *testing.T) {
	f := storetest.New(t)
	w := Workload{Name: "app1", Image: "registry.example.com/team/app:latest", Created: time.Unix(1, 0)}
	state, err := ImageStateOf(f.Store, w)
	if err != nil || !state.Of(w) {
		t.Fatalf("the state of a container with none = %v, %v; want an empty one of it", state, err)
	}
	if r, err := state.Record(); err != nil || !r.Deleted {
		t.Errorf("the record of an empty state = %v, %v; want a deletion", r, err)
	}
	state.Rec.Check = &pb.ImageCheck{State: pb.ImageCheck_STATE_CURRENT}
	r, err := state.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(r); err != nil {
		t.Errorf("Check refuses the record: %v", err)
	}
	if _, err := f.Store.Put(f.Clock, r.Key, r.Value, false); err != nil {
		t.Fatal(err)
	}
	anew, other := w, w
	anew.Created = time.Unix(2, 0)
	other.Image = "registry.example.com/team/app:other"
	for _, c := range []struct {
		of     Workload
		counts bool
	}{{w, true}, {anew, false}, {other, false}} {
		got, err := ImageStateOf(f.Store, c.of)
		if err != nil || (got.Rec.GetCheck() != nil) != c.counts {
			t.Errorf("the state of %+v = %v, %v; want it to count: %v", c.of, got, err, c.counts)
		}
	}
	all, err := ImageStates(f.Store)
	if err != nil || len(all) != 1 || all[0].Name != "app1" || !proto.Equal(all[0].Rec, state.Rec) {
		t.Errorf("ImageStates = %v, %v; want app1's", all, err)
	}
}

func TestText(t *testing.T) {
	long := strings.Repeat("a", maxText-1) + "é"
	for in, want := range map[string]string{"no answer": "no answer", "a\xffb": "a\uFFFDb", long: long[:maxText-1]} {
		if got := Text(in); got != want {
			t.Errorf("Text(%.20q...) = %.20q..., %d bytes; want %d", in, got, len(got), len(want))
		}
	}
}
