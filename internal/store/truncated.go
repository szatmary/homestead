package store

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
)

// bbolt maps a store file into memory and trusts the high-water mark its
// meta pages record: a file cut shorter than that mark makes bbolt read past
// the file's end as it opens it, which crashes the process, or panics, rather
// than failing. checkNotTruncated reads the meta pages first, so that such a
// file is refused with an error instead.
//
// A meta page, as bbolt writes it in the machine's byte order: a 16-byte page
// header, then magic, version, page size and flags (4 bytes each), the root
// bucket (16 bytes), the freelist's page, the high-water mark (the count of
// pages in use), the transaction id, and a checksum (8 bytes each): FNV-1a 64
// of every byte before it.
const (
	metaStart     = 16 // after the page header
	metaLen       = 64
	metaMagic     = 0xED0CDAED
	metaVersion   = 2
	metaPageSize  = 8
	metaPgid      = 40
	metaChecksum  = 56
	minPageSize   = 1024
	pageSizeSteps = 15 // the page sizes bbolt looks for page 1 at: 1 KiB to 16 MiB
)

// checkNotTruncated returns an error if the store file at path is shorter
// than the high-water mark of a valid meta page says: it has been truncated.
// A file it finds no valid meta page in is left to bbolt to refuse; so is an
// empty one, which bbolt initializes.
func checkNotTruncated(path string) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	needed, err := highWaterMark(f)
	if err != nil {
		return err
	}
	if needed > info.Size() {
		return fmt.Errorf("the file is truncated: it is %d bytes, where its header says %d", info.Size(), needed)
	}
	return nil
}

// highWaterMark returns the largest size, in bytes, that a valid meta page in
// f says the file holds, or 0 if f holds no valid meta page. Page 0 is at the
// file's start, and page 1 one page size after it: the page size each valid
// meta page records must be where it was found.
func highWaterMark(f *os.File) (int64, error) {
	var most int64
	offsets := []int64{0}
	for i := range pageSizeSteps {
		offsets = append(offsets, minPageSize<<i)
	}
	for _, off := range offsets {
		pageSize, pages, ok, err := readMeta(f, off)
		if err != nil {
			return 0, err
		}
		if !ok || (off != 0 && int64(pageSize) != off) {
			continue
		}
		most = max(most, int64(pageSize)*int64(pages))
	}
	return most, nil
}

// readMeta reads the meta page at offset off of f: its page size and
// high-water mark, in pages. ok is false if f holds no valid meta page there.
func readMeta(f *os.File, off int64) (pageSize uint32, pages uint64, ok bool, err error) {
	var buf [metaStart + metaLen]byte
	if _, err := f.ReadAt(buf[:], off); errors.Is(err, io.EOF) {
		return 0, 0, false, nil
	} else if err != nil {
		return 0, 0, false, err
	}
	m := buf[metaStart:]
	order := binary.NativeEndian
	h := fnv.New64a()
	h.Write(m[:metaChecksum])
	if order.Uint32(m) != metaMagic || order.Uint32(m[4:]) != metaVersion || order.Uint64(m[metaChecksum:]) != h.Sum64() {
		return 0, 0, false, nil
	}
	return order.Uint32(m[metaPageSize:]), order.Uint64(m[metaPgid:]), true, nil
}
