package records

import (
	"bytes"
	"testing"

	"github.com/szatmary/homestead/internal/store"
)

// An erase record passes Check only under a container's name, and only with a
// value that decodes; EraseValue writes one that does, and CheckedErase reads
// back the name.
func TestCheckedErase(t *testing.T) {
	value, err := EraseValue()
	if err != nil {
		t.Fatal(err)
	}
	runCheckCases(t, map[string]checkCase{
		"a container's name":       {r: store.Record{Key: EraseKey("web"), Value: value}},
		"a deleted record":         {r: store.Record{Key: EraseKey("web"), Deleted: true}},
		"a bad name":               {r: store.Record{Key: EraseKey("Web App"), Value: value}, wantErr: `erase record "Web App"`},
		"a value that won't parse": {r: store.Record{Key: EraseKey("web"), Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode erase record"},
		"a value too long":         {r: store.Record{Key: EraseKey("web"), Value: bytes.Repeat([]byte{0}, maxEraseRecordBytes+1)}, wantErr: "more than the 1024"},
	})
	if got, err := CheckedErase(store.Record{Key: EraseKey("web"), Value: value}); err != nil || got != "web" {
		t.Errorf("CheckedErase of EraseValue = %q, %v; want web", got, err)
	}
}
