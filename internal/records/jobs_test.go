package records

import (
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/store/storetest"
)

func TestCheckJob(t *testing.T) {
	ts := func(sec int64) *timestamppb.Timestamp { return timestamppb.New(time.Unix(sec, 0)) }
	// with is a record that passes, changed by change.
	with := func(change func(*pb.JobRecord)) store.Record {
		rec := &pb.JobRecord{
			Schedule:  "0 4 * * *",
			Zone:      "America/Los_Angeles",
			Procedure: "ImagesService/Check",
			Created:   ts(1),
			Changed:   ts(2),
		}
		change(rec)
		return store.Record{Key: store.Key{Kind: store.KindJob, ID: "check-images"}, Value: encode(t, rec)}
	}
	capitals := with(func(*pb.JobRecord) {})
	capitals.Key.ID = "Check-Images"
	done := &pb.JobRun{Due: ts(10), Started: ts(11), Finished: ts(12), Result: pb.JobRun_RESULT_DONE}
	runCheckCases(t, map[string]checkCase{
		"a plain job":  {r: with(func(*pb.JobRecord) {})},
		"another zone": {r: with(func(rec *pb.JobRecord) { rec.Zone = "Europe/Paris" })},
		"a done run":   {r: with(func(rec *pb.JobRecord) { rec.LastRun = done })},
		"a missed run": {r: with(func(rec *pb.JobRecord) { rec.LastRun = &pb.JobRun{Due: ts(10), Result: pb.JobRun_RESULT_MISSED} })},
		"a running run": {r: with(func(rec *pb.JobRecord) {
			rec.LastRun = &pb.JobRun{Due: ts(10), Started: ts(11), Result: pb.JobRun_RESULT_RUNNING}
		})},
		"a deleted one": {r: store.Record{Key: store.Key{Kind: store.KindJob, ID: "check-images"}, Deleted: true}},

		"a bad name":             {r: capitals, wantErr: "Check-Images"},
		"a bad schedule":         {r: with(func(rec *pb.JobRecord) { rec.Schedule = "@daily" }), wantErr: "schedule"},
		"no zone":                {r: with(func(rec *pb.JobRecord) { rec.Zone = "" }), wantErr: "name an IANA time zone"},
		"the reader's zone":      {r: with(func(rec *pb.JobRecord) { rec.Zone = "Local" }), wantErr: "name an IANA time zone"},
		"the reader's localtime": {r: with(func(rec *pb.JobRecord) { rec.Zone = "localtime" }), wantErr: "name an IANA time zone"},
		// The leader skips a job whose zone it can't load: replication takes it.
		"an unknown zone":   {r: with(func(rec *pb.JobRecord) { rec.Zone = "Nowhere/Nowhere" })},
		"no procedure":      {r: with(func(rec *pb.JobRecord) { rec.Procedure = "" }), wantErr: "names no procedure"},
		"no created":        {r: with(func(rec *pb.JobRecord) { rec.Created = nil }), wantErr: "created time"},
		"no changed":        {r: with(func(rec *pb.JobRecord) { rec.Changed = nil }), wantErr: "changed time"},
		"a run with no due": {r: with(func(rec *pb.JobRecord) { rec.LastRun = &pb.JobRun{Result: pb.JobRun_RESULT_DONE} }), wantErr: "due time"},
		"a run with no result": {r: with(func(rec *pb.JobRecord) {
			rec.LastRun = &pb.JobRun{Due: ts(10)}
		}), wantErr: "no result"},
		"a running run with no start": {r: with(func(rec *pb.JobRecord) {
			rec.LastRun = &pb.JobRun{Due: ts(10), Result: pb.JobRun_RESULT_RUNNING}
		}), wantErr: "start time"},
		"a done run with no finish": {r: with(func(rec *pb.JobRecord) {
			rec.LastRun = &pb.JobRun{Due: ts(10), Started: ts(11), Result: pb.JobRun_RESULT_DONE}
		}), wantErr: "finish time"},
		"a value that won't parse": {r: store.Record{Key: store.Key{Kind: store.KindJob, ID: "check-images"}, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode job record"},
	})
}

func TestZone(t *testing.T) {
	// The machine-local names are refused by name: whether "localtime" would
	// load differs from one system to the next.
	for _, name := range []string{"", "Local", "localtime"} {
		if zone, err := Zone(name); err == nil || !strings.Contains(err.Error(), "name an IANA time zone") {
			t.Errorf("Zone(%q) = %v, %v; want it refused by name", name, zone, err)
		}
	}
	if zone, err := Zone("Nowhere/Nowhere"); err == nil {
		t.Errorf("Zone(Nowhere/Nowhere) = %v; want an error", zone)
	}
	zone, err := Zone("America/New_York")
	if err != nil || zone == nil || zone.String() != "America/New_York" {
		t.Errorf("Zone(America/New_York) = %v, %v; want that zone", zone, err)
	}
}

func TestCheckJobName(t *testing.T) {
	for name, ok := range map[string]bool{
		"check-images": true,
		"a":            true,
		"app1":         true,
		"":             false,
		"Check":        false,
		"has space":    false,
		"-leading":     false,
		"trailing-":    false,
		"under_score":  false,
	} {
		if err := CheckJobName(name); (err == nil) != ok {
			t.Errorf("CheckJobName(%q) = %v; want ok=%t", name, err, ok)
		}
	}
}

// A job round-trips through the store, and Jobs and JobNamed read it back.
func TestJobsRoundTrip(t *testing.T) {
	f := storetest.New(t)
	job := Job{Name: "check-images", Rec: &pb.JobRecord{
		Schedule:  "0 4 * * *",
		Zone:      "America/Los_Angeles",
		Procedure: "ImagesService/Check",
		Created:   timestamppb.New(time.Unix(1, 0)),
		Changed:   timestamppb.New(time.Unix(2, 0)),
	}}
	rec, err := job.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(rec); err != nil {
		t.Fatalf("Check refuses the record: %v", err)
	}
	if _, err := f.Store.Put(f.Clock, rec.Key, rec.Value, false); err != nil {
		t.Fatal(err)
	}
	got, ok, err := JobNamed(f.Store, "check-images")
	if err != nil || !ok || got.Name != "check-images" || !proto.Equal(got.Rec, job.Rec) {
		t.Fatalf("JobNamed = %+v, %t, %v; want the job", got, ok, err)
	}
	if _, ok, _ := JobNamed(f.Store, "absent"); ok {
		t.Errorf("JobNamed(absent) found a job")
	}
	all, err := Jobs(f.Store)
	if err != nil || len(all) != 1 || all[0].Name != "check-images" {
		t.Fatalf("Jobs = %v, %v; want the one job", all, err)
	}
}
