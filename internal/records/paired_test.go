package records

import (
	"testing"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/store"
)

func pairedRecord(t *testing.T, id string, p *pb.PairedRecord) store.Record {
	t.Helper()
	return store.Record{Key: store.Key{Kind: store.KindPaired, ID: id}, Value: encode(t, p)}
}

func TestCheckPaired(t *testing.T) {
	id, node := uuid.New().String(), uuid.New().String()
	good := func() *pb.PairedRecord {
		return &pb.PairedRecord{Container: "db", NodeId: node, Created: []string{"/data", "/data/db"}}
	}
	with := func(change func(*pb.PairedRecord)) *pb.PairedRecord {
		p := good()
		change(p)
		return p
	}
	runCheckCases(t, map[string]checkCase{
		"a record":                   {r: pairedRecord(t, id, good())},
		"one marked for erasure":     {r: pairedRecord(t, id, with(func(p *pb.PairedRecord) { p.Erase = true }))},
		"no paths created":           {r: pairedRecord(t, id, with(func(p *pb.PairedRecord) { p.Created = nil }))},
		"a deleted record":           {r: store.Record{Key: store.Key{Kind: store.KindPaired, ID: id}, Deleted: true}},
		"an ID that is no UUID":      {r: pairedRecord(t, "db", good()), wantErr: "canonical UUID"},
		"an ID in capitals":          {r: pairedRecord(t, "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA", good()), wantErr: "canonical UUID"},
		"a container in capitals":    {r: pairedRecord(t, id, with(func(p *pb.PairedRecord) { p.Container = "Db" })), wantErr: "Db"},
		"the reserved container new": {r: pairedRecord(t, id, with(func(p *pb.PairedRecord) { p.Container = "new" })), wantErr: "new"},
		"no node":                    {r: pairedRecord(t, id, with(func(p *pb.PairedRecord) { p.NodeId = "" })), wantErr: "not a node ID"},
		"a node that is no UUID":     {r: pairedRecord(t, id, with(func(p *pb.PairedRecord) { p.NodeId = "mini" })), wantErr: `"mini"`},
		"the nil node":               {r: pairedRecord(t, id, with(func(p *pb.PairedRecord) { p.NodeId = uuid.Nil.String() })), wantErr: "not a node ID"},
		"a relative path":            {r: pairedRecord(t, id, with(func(p *pb.PairedRecord) { p.Created = []string{"data"} })), wantErr: `"data"`},
		"an unclean path":            {r: pairedRecord(t, id, with(func(p *pb.PairedRecord) { p.Created = []string{"/data/"} })), wantErr: `"/data/"`},
		"the root":                   {r: pairedRecord(t, id, with(func(p *pb.PairedRecord) { p.Created = []string{"/"} })), wantErr: `"/"`},
		"a path twice":               {r: pairedRecord(t, id, with(func(p *pb.PairedRecord) { p.Created = []string{"/data", "/data"} })), wantErr: "twice"},
		"a value that won't parse":   {r: store.Record{Key: store.Key{Kind: store.KindPaired, ID: id}, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode paired record"},
	})
}

func TestPairedValueChecksBeforeEncoding(t *testing.T) {
	id := uuid.New()
	if _, err := PairedValue(id, &pb.PairedRecord{Container: "db", NodeId: "mini"}); err == nil {
		t.Error("PairedValue accepted a node that is no node ID")
	}
	if _, err := PairedValue(id, &pb.PairedRecord{Container: "db", NodeId: uuid.NewString()}); err != nil {
		t.Errorf("PairedValue refused a good record: %v", err)
	}
}

func paired(container string, node uuid.UUID, erase bool) Paired {
	return Paired{ID: uuid.New(), Container: container, Node: node, Erase: erase}
}

func TestLivePairedSkipsErase(t *testing.T) {
	node, other := uuid.New(), uuid.New()
	erasing, live := paired("db", node, true), paired("db", node, false)
	ps := []Paired{erasing, paired("db", other, false), paired("web", node, false), live}
	got, ok := LivePaired(ps, "db", node)
	if !ok || got.ID != live.ID {
		t.Errorf("LivePaired = %v, %v; want the record not marked for erasure, %v", got.ID, ok, live.ID)
	}
	if _, ok := LivePaired([]Paired{erasing}, "db", node); ok {
		t.Error("LivePaired returned a record marked for erasure")
	}
}

// Two live records of one container on one node, as a leader change before
// the first replicated can leave: the one with folders made is the
// container's, and of those the oldest, whatever their key order.
func TestLivePairedPrefersMadeThenOldest(t *testing.T) {
	node := uuid.New()
	at := func(wall int64, created ...string) Paired {
		p := paired("db", node, false)
		p.Stamp, p.Created = hlc.Stamp{Wall: wall}, created
		return p
	}
	empty, made := at(2), at(1, "/data")
	if got, _ := LivePaired([]Paired{empty, made}, "db", node); got.ID != made.ID {
		t.Errorf("LivePaired = %v; want the record with folders made, %v", got.ID, made.ID)
	}
	newerMade := at(3, "/data")
	if got, _ := LivePaired([]Paired{empty, newerMade}, "db", node); got.ID != newerMade.ID {
		t.Errorf("LivePaired = %v; want the record with folders made, though newer, %v", got.ID, newerMade.ID)
	}
	older, newer := at(1, "/data"), at(2, "/data")
	if got, _ := LivePaired([]Paired{newer, older}, "db", node); got.ID != older.ID {
		t.Errorf("LivePaired = %v; want the oldest, %v", got.ID, older.ID)
	}
	if got, _ := LivePaired([]Paired{at(3), empty}, "db", node); got.ID != empty.ID {
		t.Errorf("LivePaired = %v; of two with none made, want the oldest, %v", got.ID, empty.ID)
	}
}

func TestKept(t *testing.T) {
	node, other := uuid.New(), uuid.New()
	using := func(name string, n uuid.UUID) Workload {
		return Workload{Name: name, Paired: quadlet.Paired{Node: n, Paths: []string{"/data"}}}
	}
	inUse := paired("db", node, false)
	orphan := paired("old", node, false)
	erasing := paired("web", node, true)
	moved := paired("moved", node, false)
	for name, tc := range map[string]struct {
		ps   []Paired
		ws   []Workload
		want []Paired
	}{
		"in use":                  {[]Paired{inUse}, []Workload{using("db", node)}, nil},
		"no workload":             {[]Paired{orphan}, nil, []Paired{orphan}},
		"a workload without any":  {[]Paired{orphan}, []Workload{{Name: "old"}}, []Paired{orphan}},
		"marked for erasure":      {[]Paired{erasing}, []Workload{using("web", node)}, []Paired{erasing}},
		"a workload on another":   {[]Paired{moved}, []Workload{using("moved", other)}, []Paired{moved}},
		"in use, then the others": {[]Paired{orphan, inUse, erasing}, []Workload{using("db", node)}, []Paired{orphan, erasing}},
	} {
		got := Kept(tc.ps, tc.ws)
		if len(got) != len(tc.want) {
			t.Errorf("%s: Kept = %v; want %v", name, got, tc.want)
			continue
		}
		for i := range got {
			if got[i].ID != tc.want[i].ID {
				t.Errorf("%s: Kept[%d] = %v; want %v", name, i, got[i].ID, tc.want[i].ID)
			}
		}
	}
}
