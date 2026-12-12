package records

import (
	"bytes"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/store"
)

// An erase record passes Check only under a container's name and the
// creation its value names, and only with a value that decodes; EraseValue
// writes one that does, and CheckedErase reads back the mark.
func TestCheckedErase(t *testing.T) {
	created := time.Date(2026, 3, 4, 5, 6, 7, 8, time.UTC)
	value, err := EraseValue(created)
	if err != nil {
		t.Fatal(err)
	}
	other, err := EraseValue(created.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	runCheckCases(t, map[string]checkCase{
		"a container's creation":   {r: store.Record{Key: EraseKey("web", created), Value: value}},
		"a deleted record":         {r: store.Record{Key: EraseKey("web", created), Deleted: true}},
		"a bad name":               {r: store.Record{Key: EraseKey("Web App", created), Value: value}, wantErr: `erase record "Web App@`},
		"no creation in its key":   {r: store.Record{Key: store.Key{Kind: store.KindErase, ID: "web"}, Value: value}, wantErr: "its key names no creation"},
		"another creation":         {r: store.Record{Key: EraseKey("web", created), Value: other}, wantErr: "as its created time gives it"},
		"no created time":          {r: store.Record{Key: EraseKey("web", created), Value: nil}, wantErr: "its created time"},
		"a value that won't parse": {r: store.Record{Key: EraseKey("web", created), Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode erase record"},
		"a value too long":         {r: store.Record{Key: EraseKey("web", created), Value: bytes.Repeat([]byte{0}, maxEraseRecordBytes+1)}, wantErr: "more than the 1024"},
	})
	if got, err := CheckedErase(store.Record{Key: EraseKey("web", created), Value: value}); err != nil || got.Name != "web" || !got.Created.Equal(created) {
		t.Errorf("CheckedErase of EraseValue = %+v, %v; want web, created %v", got, err, created)
	}
}
