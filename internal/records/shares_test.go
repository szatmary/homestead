package records

import (
	"bytes"
	"strings"
	"testing"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/store"
)

const shareID = "6f1c2a4e-1b7d-4c39-9e0a-3f5b8d2c7a10"

// testShare returns a share that passes Check, its password a stand-in for
// a sealed one.
func testShare() Share {
	return Share{ID: shareID, ShareRecord: &pb.ShareRecord{
		Name:      "Media",
		Machine:   "nas.example",
		Share:     "media",
		User:      "alice",
		Password:  bytes.Repeat([]byte{7}, sealOverhead+8),
		DataKeyId: strings.Repeat("ab", DataKeyIDBytes),
	}}
}

// A share record passes Check only under a canonical UUID, with fields that
// follow the rules of shares, a data key ID and a sealed password;
// ShareValue writes one that does, and CheckedShare reads it back.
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
		"a share":                  {r: store.Record{Key: key, Value: value}},
		"a deleted record":         {r: store.Record{Key: key, Deleted: true}},
		"no UUID":                  {r: store.Record{Key: ShareKey("media"), Value: value}, wantErr: "not a UUID"},
		"an upper-case UUID":       {r: store.Record{Key: ShareKey(strings.ToUpper(shareID)), Value: value}, wantErr: "not a canonical UUID"},
		"the nil UUID":             {r: store.Record{Key: ShareKey("00000000-0000-0000-0000-000000000000"), Value: value}, wantErr: "nil UUID"},
		"a bad name":               {r: store.Record{Key: key, Value: changed(func(s *pb.ShareRecord) { s.Name = " Media" })}, wantErr: "the name starts or ends with a space"},
		"a bad machine":            {r: store.Record{Key: key, Value: changed(func(s *pb.ShareRecord) { s.Machine = "nas_1" })}, wantErr: "the machine has a"},
		"a bad share":              {r: store.Record{Key: key, Value: changed(func(s *pb.ShareRecord) { s.Share = "a/b" })}, wantErr: "the share has a /"},
		"no user":                  {r: store.Record{Key: key, Value: changed(func(s *pb.ShareRecord) { s.User = "" })}, wantErr: "the user is empty"},
		"a bad data key ID":        {r: store.Record{Key: key, Value: changed(func(s *pb.ShareRecord) { s.DataKeyId = "k" })}, wantErr: "data_key_id"},
		"no sealed password":       {r: store.Record{Key: key, Value: changed(func(s *pb.ShareRecord) { s.Password = make([]byte, sealOverhead) })}, wantErr: "seals no password"},
		"a value that won't parse": {r: store.Record{Key: key, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode share record"},
		"a value too long":         {r: store.Record{Key: key, Value: bytes.Repeat([]byte{0}, maxShareRecordBytes+1)}, wantErr: "more than the 2048"},
	})
	got, err := CheckedShare(store.Record{Key: key, Value: value})
	if err != nil || got.ID != shareID || got.GetName() != "Media" {
		t.Errorf("CheckedShare of ShareValue = %v, %v; want the share", got, err)
	}
	s := testShare()
	s.Name = ""
	if _, err := ShareValue(s); err == nil {
		t.Error("ShareValue of a share with no name = nil error, want Check's")
	}
}
