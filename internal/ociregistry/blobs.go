package ociregistry

import (
	"bufio"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
)

// pieceSize is the size an upload's small writes are gathered into, and the
// size it is read back in: a Synced folder takes at most 1 MiB in one call,
// and few large calls cost it less than many small ones.
const pieceSize = 1 << 20

// getBlob answers GET and HEAD of a blob, with Range.
func (s *Server) getBlob(w http.ResponseWriter, r *http.Request, _ repository, ref string) error {
	d, err := parseDigest(ref)
	if err != nil {
		return err
	}
	f, err := s.files.Open(blobFile(d))
	if errors.Is(err, fs.ErrNotExist) {
		return fail(http.StatusNotFound, codeBlobUnknown, "no blob %s", d)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Docker-Content-Digest", string(d))
	content := &failureKeeping{SectionReader: io.NewSectionReader(f, 0, f.Size())}
	http.ServeContent(w, r, "", time.Time{}, content)
	switch {
	case errors.Is(content.err, ErrUnavailable):
		s.log.Info("a blob's answer was cut short: the registry's folder can't be reached here any more", "blob", d, "err", content.err)
	case content.err != nil:
		s.log.Error("reading a blob failed as it was served", "blob", d, "err", content.err)
	}
	return nil
}

// failureKeeping is a blob's reader that keeps its first read failure, which
// http.ServeContent drops: the client sees the answer cut short, and the
// failure must be logged.
type failureKeeping struct {
	*io.SectionReader
	err error
}

func (r *failureKeeping) Read(p []byte) (int, error) {
	n, err := r.SectionReader.Read(p)
	if err != nil && err != io.EOF && r.err == nil {
		r.err = err
	}
	return n, err
}

// startUpload answers POST: it mounts a blob already present with ?mount=,
// takes a whole blob with ?digest=, or starts an upload.
func (s *Server) startUpload(w http.ResponseWriter, r *http.Request, repo repository, _ string) error {
	q := r.URL.Query()
	if q.Has("mount") {
		d, err := parseDigest(q.Get("mount"))
		if err != nil {
			return err
		}
		// Every repository shares the blobs, so a blob present is mounted
		// already, from whichever repository; one absent starts an upload, as
		// the protocol asks.
		_, err = s.files.Stat(blobFile(d))
		if err == nil {
			created(w, repo.apiPath("blobs/"+string(d)), d)
			return nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	var whole digest
	if q.Has("digest") {
		var err error
		if whole, err = parseDigest(q.Get("digest")); err != nil {
			return err
		}
	}
	// No other call knows the new upload yet: it needs no lock.
	u := upload(uuid.NewString())
	if err := s.writeFile(u.file(), nil); err != nil {
		return err
	}
	if whole == "" {
		uploadAccepted(w, http.StatusAccepted, repo, u, 0)
		return nil
	}
	if _, err := s.appendBody(u, r.Body); err != nil {
		return err
	}
	if err := s.finish(u, whole); err != nil {
		return err
	}
	created(w, repo.apiPath("blobs/"+string(whole)), whole)
	return nil
}

// contentRange is the protocol's Content-Range of a chunk: the offsets of its
// first and last bytes.
var contentRange = regexp.MustCompile(`^([0-9]+)-([0-9]+)$`)

// patchUpload answers PATCH: it adds a chunk to the end of an upload. A
// chunk with a Content-Range must start where the upload ends, and its
// Content-Length must match the range.
func (s *Server) patchUpload(w http.ResponseWriter, r *http.Request, repo repository, id string) error {
	u, err := parseUpload(id)
	if err != nil {
		return err
	}
	defer s.uploads.lock(u)()
	size, err := s.uploadSize(u)
	if err != nil {
		return err
	}
	if cr := r.Header.Get("Content-Range"); cr != "" {
		m := contentRange.FindStringSubmatch(cr)
		if m == nil {
			return fail(http.StatusBadRequest, codeBlobUploadInvalid, "the Content-Range %q isn't first-last", cr)
		}
		first, err1 := strconv.ParseInt(m[1], 10, 64)
		last, err2 := strconv.ParseInt(m[2], 10, 64)
		if err1 != nil || err2 != nil || last < first {
			return fail(http.StatusBadRequest, codeBlobUploadInvalid, "the Content-Range %q isn't first-last", cr)
		}
		if first != size {
			return fail(http.StatusRequestedRangeNotSatisfiable, codeBlobUploadInvalid, "the chunk starts at %d, and the upload has %d bytes", first, size)
		}
		if r.ContentLength != last-first+1 {
			return fail(http.StatusBadRequest, codeBlobUploadInvalid, "the Content-Range %q is of %d bytes, and the Content-Length is %d", cr, last-first+1, r.ContentLength)
		}
	}
	n, err := s.appendBody(u, r.Body)
	if err != nil {
		return err
	}
	uploadAccepted(w, http.StatusAccepted, repo, u, size+n)
	return nil
}

// finishUpload answers PUT ?digest=: it adds the last chunk, when the call
// carries one, and makes the upload the blob of its digest.
func (s *Server) finishUpload(w http.ResponseWriter, r *http.Request, repo repository, id string) error {
	u, err := parseUpload(id)
	if err != nil {
		return err
	}
	d, err := parseDigest(r.URL.Query().Get("digest"))
	if err != nil {
		return err
	}
	defer s.uploads.lock(u)()
	if _, err := s.appendBody(u, r.Body); err != nil {
		return err
	}
	if err := s.finish(u, d); err != nil {
		return err
	}
	created(w, repo.apiPath("blobs/"+string(d)), d)
	return nil
}

// uploadStatus answers GET of an upload: how much of it there is.
func (s *Server) uploadStatus(w http.ResponseWriter, _ *http.Request, repo repository, id string) error {
	u, err := parseUpload(id)
	if err != nil {
		return err
	}
	size, err := s.uploadSize(u)
	if err != nil {
		return err
	}
	uploadAccepted(w, http.StatusNoContent, repo, u, size)
	return nil
}

// cancelUpload answers DELETE of an upload.
func (s *Server) cancelUpload(w http.ResponseWriter, _ *http.Request, _ repository, id string) error {
	u, err := parseUpload(id)
	if err != nil {
		return err
	}
	defer s.uploads.lock(u)()
	err = s.files.Remove(u.file())
	if errors.Is(err, fs.ErrNotExist) {
		return u.unknown()
	}
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// upload is an upload under way, by its id: a UUID in its canonical form,
// which this server made.
type upload string

// parseUpload checks id is an upload's, so no path.
func parseUpload(id string) (upload, error) {
	if parsed, err := uuid.Parse(id); err != nil || parsed.String() != id {
		return "", upload(id).unknown()
	}
	return upload(id), nil
}

func (u upload) file() string { return uploadsDir + "/" + string(u) }

func (u upload) unknown() error {
	return fail(http.StatusNotFound, codeBlobUploadUnknown, "no upload %q", string(u))
}

// uploadLocks let one call at a time change an upload: a chunk added while
// it finishes would land in the blob after its digest was checked. Only the
// services in charge serve the registry, so locks in the process are enough.
type uploadLocks struct {
	mu    sync.Mutex
	locks map[upload]*uploadLock
}

// uploadLock is one upload's lock, and how many calls hold it or wait for
// it. It goes with the last of them.
type uploadLock struct {
	sync.Mutex
	calls int
}

// lock waits for u's lock, and returns its unlock.
func (l *uploadLocks) lock(u upload) (unlock func()) {
	l.mu.Lock()
	ul := l.locks[u]
	if ul == nil {
		ul = &uploadLock{}
		l.locks[u] = ul
	}
	ul.calls++
	l.mu.Unlock()
	ul.Lock()
	return func() {
		ul.Unlock()
		l.mu.Lock()
		defer l.mu.Unlock()
		if ul.calls--; ul.calls == 0 {
			delete(l.locks, u)
		}
	}
}

// uploadSize is how many bytes u has.
func (s *Server) uploadSize(u upload) (int64, error) {
	info, err := s.files.Stat(u.file())
	if errors.Is(err, fs.ErrNotExist) {
		return 0, u.unknown()
	}
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// appendBody adds body to the end of u, syncing it each SyncEvery bytes and
// at the end, and returns how many bytes it added. An upload that fills the
// disk is deleted (noSpace). u's lock is held, or u is new.
func (s *Server) appendBody(u upload, body io.Reader) (int64, error) {
	f, err := s.files.Append(u.file())
	if errors.Is(err, fs.ErrNotExist) {
		return 0, u.unknown()
	}
	if err != nil {
		return 0, err
	}
	sw := &syncingWriter{f: f}
	pieces := bufio.NewWriterSize(sw, pieceSize)
	n, err := io.Copy(pieces, body)
	if err == nil {
		err = pieces.Flush()
	}
	if err == nil && sw.unsynced > 0 {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if errors.Is(err, syscall.ENOSPC) {
		return n, s.noSpace(u, err)
	}
	return n, err
}

// noSpace deletes u, whose write failed with err as the disk is full: kept,
// it would fill every copy of the folder for UploadGrace, and its client
// can't finish it. The client is told so in the protocol's error. The
// distribution spec has no code for a full disk: BLOB_UPLOAD_INVALID says
// the upload can't go on. 413 says the server can't take what was sent,
// and is a 4xx: Podman's and Docker's clients show the message of a 4xx
// alone.
func (s *Server) noSpace(u upload, err error) error {
	if rmErr := s.files.Remove(u.file()); rmErr != nil {
		return errors.Join(err, fmt.Errorf("deleting the upload %s: %w", u, rmErr))
	}
	s.log.Warn("an upload filled the registry's disk, and was deleted", "upload", u, "err", err)
	return fail(http.StatusRequestEntityTooLarge, codeBlobUploadInvalid, "no space on the node in charge")
}

// syncingWriter writes to an upload's file, syncing it each time SyncEvery
// more bytes are in it.
type syncingWriter struct {
	f        WriteFile
	unsynced int64
}

func (w *syncingWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := min(int64(len(p)), SyncEvery-w.unsynced)
		k, err := w.f.Write(p[:n])
		written += k
		w.unsynced += int64(k)
		if err != nil {
			return written, err
		}
		if w.unsynced == SyncEvery {
			if err := w.f.Sync(); err != nil {
				return written, err
			}
			w.unsynced = 0
		}
		p = p[n:]
	}
	return written, nil
}

// finish checks that u has the digest d, by reading it back, as an upload
// outlives the services that took its chunks, and renames it into the blob's
// place. An upload with another digest is deleted: its client must start
// again. u's lock is held, or u is new.
func (s *Server) finish(u upload, d digest) error {
	got, err := s.fileDigest(u.file())
	if errors.Is(err, fs.ErrNotExist) {
		return u.unknown()
	}
	if err != nil {
		return err
	}
	if got != d {
		if err := s.files.Remove(u.file()); err != nil {
			return err
		}
		return fail(http.StatusBadRequest, codeDigestInvalid, "the upload's digest is %s, not %s", got, d)
	}
	s.named.RLock()
	defer s.named.RUnlock()
	return s.files.Rename(u.file(), blobFile(d))
}

// fileDigest is the digest of the file name.
func (s *Server) fileDigest(name string) (digest, error) {
	f, err := s.files.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, io.NewSectionReader(f, 0, f.Size()), make([]byte, pieceSize)); err != nil {
		return "", fmt.Errorf("reading %s: %w", name, err)
	}
	return sumDigest(h.Sum(nil)), nil
}

// uploadAccepted answers status for u, under way in repo with size bytes.
func uploadAccepted(w http.ResponseWriter, status int, repo repository, u upload, size int64) {
	h := w.Header()
	h.Set("Location", repo.apiPath("blobs/uploads/"+string(u)))
	// The Range is of the bytes received; an empty upload's is 0-0, as the
	// CNCF registry answers.
	h.Set("Range", fmt.Sprintf("0-%d", max(size-1, 0)))
	h.Set("Docker-Upload-UUID", string(u))
	h.Set("Content-Length", "0")
	w.WriteHeader(status)
}
