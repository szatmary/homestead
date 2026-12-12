package records

import (
	"bytes"
	"strings"
	"testing"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/store"
)

const (
	shareID     = "6f1c2a4e-1b7d-4c39-9e0a-3f5b8d2c7a10"
	shareNodeID = "0b9e4f7a-5c21-4d8e-a6f3-2e7d1c9b8a54"
)

// testShare returns a share that passes Check.
func testShare() Share {
	return Share{ID: shareID, Node: uuid.MustParse(shareNodeID), ShareRecord: &pb.ShareRecord{Name: "Media", NodeId: shareNodeID, Path: "/srv/media"}}
}

// A share record passes Check only under a canonical UUID, with a name and
// a folder that follow the rules of shares, on a node named by a canonical
// UUID; ShareValue writes one that does, and CheckedShare reads it back.
func TestCheckedShare(t *testing.T) {
	value, err := ShareValue(testShare())
	if err != nil {
		t.Fatal(err)
	}
	changed := func(change func(*pb.ShareRecord)) []byte {
		s := testShare()
		change(s.ShareRecord)
		v, err := marshalShare(s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	key := ShareKey(shareID)
	runCheckCases(t, map[string]checkCase{
		"a share":                   {r: store.Record{Key: key, Value: value}},
		"a deleted record":          {r: store.Record{Key: key, Deleted: true}},
		"no UUID":                   {r: store.Record{Key: ShareKey("media"), Value: value}, wantErr: "its ID is not a UUID"},
		"an upper-case UUID":        {r: store.Record{Key: ShareKey(strings.ToUpper(shareID)), Value: value}, wantErr: "not a canonical UUID"},
		"the nil UUID":              {r: store.Record{Key: ShareKey("00000000-0000-0000-0000-000000000000"), Value: value}, wantErr: "nil UUID"},
		"a bad name":                {r: store.Record{Key: key, Value: changed(func(s *pb.ShareRecord) { s.Name = " Media" })}, wantErr: "the name starts or ends with a space"},
		"no node":                   {r: store.Record{Key: key, Value: changed(func(s *pb.ShareRecord) { s.NodeId = "" })}, wantErr: "node_id is not a UUID"},
		"an upper-case node":        {r: store.Record{Key: key, Value: changed(func(s *pb.ShareRecord) { s.NodeId = strings.ToUpper(shareNodeID) })}, wantErr: "node_id is not a canonical UUID"},
		"a relative folder":         {r: store.Record{Key: key, Value: changed(func(s *pb.ShareRecord) { s.Path = "srv/media" })}, wantErr: "the folder doesn't start with /"},
		"a folder that isn't clean": {r: store.Record{Key: key, Value: changed(func(s *pb.ShareRecord) { s.Path = "/srv/media/" })}, wantErr: "write the folder as /srv/media"},
		"a value that won't parse":  {r: store.Record{Key: key, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode share record"},
		"a value too long":          {r: store.Record{Key: key, Value: bytes.Repeat([]byte{0}, maxShareRecordBytes+1)}, wantErr: "more than the 2048"},
	})
	got, err := CheckedShare(store.Record{Key: key, Value: value})
	if err != nil || got.ID != shareID || got.Node != uuid.MustParse(shareNodeID) || got.GetName() != "Media" || got.GetPath() != "/srv/media" {
		t.Errorf("CheckedShare of ShareValue = %v, %v; want the share", got, err)
	}
	s := testShare()
	s.Name = ""
	if _, err := ShareValue(s); err == nil {
		t.Error("ShareValue of a share with no name = nil error, want Check's")
	}
}
