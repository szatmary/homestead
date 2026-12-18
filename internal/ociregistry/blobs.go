package ociregistry

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"regexp"
	"strconv"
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
	http.ServeContent(w, r, "", time.Time{}, io.NewSectionReader(f, 0, f.Size()))
	return nil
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
			blobCreated(w, repo, d)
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
	blobCreated(w, repo, whole)
	return nil
}

// contentRange is the protocol's Content-Range of a chunk: the offsets of its
// first and last bytes.
var contentRange = regexp.MustCompile(`^([0-9]+)-[0-9]+$`)

// patchUpload answers PATCH: it adds a chunk to the end of an upload.
func (s *Server) patchUpload(w http.ResponseWriter, r *http.Request, repo repository, id string) error {
	u, err := parseUpload(id)
	if err != nil {
		return err
	}
	size, err := s.uploadSize(u)
	if err != nil {
		return err
	}
	if cr := r.Header.Get("Content-Range"); cr != "" {
		m := contentRange.FindStringSubmatch(cr)
		if m == nil {
			return fail(http.StatusBadRequest, codeBlobUploadInvalid, "the Content-Range %q isn't first-last", cr)
		}
		if start, err := strconv.ParseInt(m[1], 10, 64); err != nil || start != size {
			return fail(http.StatusRequestedRangeNotSatisfiable, codeBlobUploadInvalid, "the chunk starts at %s, and the upload has %d bytes", m[1], size)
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
	if _, err := s.appendBody(u, r.Body); err != nil {
		return err
	}
	if err := s.finish(u, d); err != nil {
		return err
	}
	blobCreated(w, repo, d)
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

func (u upload) file() string { return "uploads/" + string(u) }

func (u upload) unknown() error {
	return fail(http.StatusNotFound, codeBlobUploadUnknown, "no upload %q", string(u))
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
// at the end, and returns how many bytes it added.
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
	return n, errors.Join(err, f.Close())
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
// again.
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
	return digest("sha256:" + hex.EncodeToString(h.Sum(nil))), nil
}

// uploadAccepted answers status for u, under way in repo with size bytes.
func uploadAccepted(w http.ResponseWriter, status int, repo repository, u upload, size int64) {
	h := w.Header()
	// The Location is a path alone: the client may reach these services
	// through another node.
	h.Set("Location", "/v2/"+repo.name+"/blobs/uploads/"+string(u))
	// The Range is of the bytes received; an empty upload's is 0-0, as the
	// CNCF registry answers.
	h.Set("Range", fmt.Sprintf("0-%d", max(size-1, 0)))
	h.Set("Docker-Upload-UUID", string(u))
	h.Set("Content-Length", "0")
	w.WriteHeader(status)
}

// blobCreated answers 201 for the blob d of repo.
func blobCreated(w http.ResponseWriter, repo repository, d digest) {
	h := w.Header()
	h.Set("Location", "/v2/"+repo.name+"/blobs/"+string(d))
	h.Set("Docker-Content-Digest", string(d))
	h.Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
}
