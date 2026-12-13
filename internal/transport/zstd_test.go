package transport

import (
	"bytes"
	"io"
	"testing"
)

// TestZstdRoundTrip compresses and decompresses twice, the second time with
// the pooled encoder and decoder.
func TestZstdRoundTrip(t *testing.T) {
	c := Zstd()
	for i := range 2 {
		src := bytes.Repeat([]byte{byte('a' + i), 'x', 'y'}, 50_000)
		var buf bytes.Buffer
		w, err := c.Compress(&buf)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(src); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if buf.Len() >= len(src)/10 {
			t.Errorf("round %d: %d bytes compressed to %d", i, len(src), buf.Len())
		}
		r, err := c.Decompress(&buf)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, src) {
			t.Fatalf("round %d: got %d bytes back, want %d", i, len(got), len(src))
		}
	}
}
