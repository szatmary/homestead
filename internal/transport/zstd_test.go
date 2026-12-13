package transport

import (
	"bytes"
	"io"
	"math/rand/v2"
	"testing"

	"github.com/klauspost/compress/zstd"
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

// zstdMessage is a message past a zstd window of 1 MiB that doesn't compress
// to nothing: random bytes, each run of them twice.
func zstdMessage(t *testing.T, size int) []byte {
	t.Helper()
	half := make([]byte, size/2)
	if _, err := rand.NewChaCha8([32]byte{9}).Read(half); err != nil {
		t.Fatal(err)
	}
	return append(half, half...)
}

// TestZstdWindowIsOneMiB has Zstd's frames ask their reader for a window of
// 1 MiB at most, and its reader refuse a frame that asks for more: each
// message is compressed on its own, and none needs more.
func TestZstdWindowIsOneMiB(t *testing.T) {
	c := Zstd()
	var buf bytes.Buffer
	w, err := c.Compress(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(zstdMessage(t, 3<<20)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	var h zstd.Header
	if err := h.Decode(buf.Bytes()); err != nil {
		t.Fatal(err)
	}
	if h.WindowSize > 1<<20 {
		t.Errorf("Zstd's frame asks for a window of %d bytes, want 1 MiB at most", h.WindowSize)
	}

	wide, err := zstd.NewWriter(nil, zstd.WithWindowSize(4<<20), zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	wide.Reset(&buf)
	if _, err := wide.Write(zstdMessage(t, 3<<20)); err != nil {
		t.Fatal(err)
	}
	if err := wide.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := c.Decompress(&buf)
	if err == nil {
		_, err = io.ReadAll(r)
	}
	if err == nil {
		t.Error("Zstd's reader read a frame that asks for a window of 4 MiB")
	}
}
