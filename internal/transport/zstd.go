package transport

import (
	"errors"
	"fmt"
	"io"
	"sync"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectgzip"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/klauspost/compress/zstd"
)

// ZstdName is the connect compression name of Zstd's compressor.
const ZstdName = "zstd"

// zstdWindow is the window of Zstd's frames, and the most its reader takes:
// a message is compressed on its own, and a window past about 1 MiB, the
// size of the messages a Cluster folder's streams send, gains nothing, while
// it costs memory on both ends.
const zstdWindow = 1 << 20

var errZstdClosed = errors.New("transport: zstd use after Close")

// NodeCompression is the compression a node's own services take, as the
// daemon serves them: zstd, which MirrorService's streams use, and gzip,
// connect's default.
func NodeCompression() connecthttp.Option {
	return connecthttp.WithCompressors(Zstd(), connectgzip.New())
}

// Zstd returns a connect compressor of zstd at its fastest level, with a
// window of 1 MiB (zstdWindow), one goroutine to each stream, its encoders
// and decoders pooled.
func Zstd() connect.Compressor { return &zstdCompressor{} }

type zstdCompressor struct {
	writers sync.Pool // of *zstdWriter
	readers sync.Pool // of *zstdReader
}

func (c *zstdCompressor) Name() string { return ZstdName }

func (c *zstdCompressor) Compress(dst io.Writer) (io.WriteCloser, error) {
	if w, ok := c.writers.Get().(*zstdWriter); ok {
		w.enc.Reset(dst)
		w.closed = false
		return w, nil
	}
	enc, err := zstd.NewWriter(dst, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(zstdWindow))
	if err != nil {
		return nil, fmt.Errorf("transport: make a zstd encoder: %w", err)
	}
	return &zstdWriter{c: c, enc: enc}, nil
}

func (c *zstdCompressor) Decompress(src io.Reader) (io.ReadCloser, error) {
	if r, ok := c.readers.Get().(*zstdReader); ok {
		if err := r.dec.Reset(src); err != nil {
			return nil, fmt.Errorf("transport: open a zstd stream: %w", err)
		}
		r.closed = false
		return r, nil
	}
	dec, err := zstd.NewReader(src, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(zstdWindow))
	if err != nil {
		return nil, fmt.Errorf("transport: open a zstd stream: %w", err)
	}
	return &zstdReader{c: c, dec: dec}, nil
}

type zstdWriter struct {
	c      *zstdCompressor
	enc    *zstd.Encoder
	closed bool
}

func (w *zstdWriter) Write(p []byte) (int, error) {
	if w.closed {
		return 0, errZstdClosed
	}
	return w.enc.Write(p)
}

func (w *zstdWriter) Flush() error {
	if w.closed {
		return errZstdClosed
	}
	return w.enc.Flush()
}

// Close ends the stream, and pools the encoder, reset to write nowhere.
func (w *zstdWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	if err := w.enc.Close(); err != nil {
		return fmt.Errorf("transport: end a zstd stream: %w", err)
	}
	w.enc.Reset(nil)
	w.c.writers.Put(w)
	return nil
}

type zstdReader struct {
	c      *zstdCompressor
	dec    *zstd.Decoder
	closed bool
}

func (r *zstdReader) Read(p []byte) (int, error) {
	if r.closed {
		return 0, errZstdClosed
	}
	return r.dec.Read(p)
}

// Close pools the decoder, let go of its stream; the stream isn't closed.
func (r *zstdReader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	if err := r.dec.Reset(nil); err != nil {
		return fmt.Errorf("transport: let go of a zstd stream: %w", err)
	}
	r.c.readers.Put(r)
	return nil
}
