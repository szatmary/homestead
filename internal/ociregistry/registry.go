// Package ociregistry serves the part of the OCI distribution API that
// Podman and Docker use to push and pull images, over a folder (Files): the
// cluster's own registry, which the services serve from a Cluster folder.
//
// The folder holds:
//   - blobs/sha256/<hex>: every blob and every manifest's bytes, shared by
//     every repository;
//   - repositories/<name>/tags/<tag>: the digest a tag names, with the
//     "/" of the repository's name written "+", which no name has;
//   - repositories/<name>/manifests/sha256/<hex>: the media type of a
//     manifest the repository holds;
//   - uploads/<id>: the data of an upload under way.
//
// Every new file is written under a temporary name, synced and renamed into
// place (writeFile), so a reader sees the old file or the whole new one, and
// what a push has been told is stored is durable.
package ociregistry

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/szatmary/homestead/internal/clock"
)

// SyncEvery is how many bytes an upload writes between syncs, so a large
// push waits for the other copies as it goes, not all at its end.
const SyncEvery = 32 << 20

// BlobGrace is how long the registry goes unwritten before the sweep
// deletes what nothing names. A push under way uploads its layers, and puts
// an index's manifests, before the manifest or the index that names them;
// it uploads its layers at once, and its small ones finish long before a
// large one; and a blob keeps the time of its upload's last write, as Files
// can't set a file's time. So nothing is deleted while any upload, blob or
// manifest was written within BlobGrace: a registry pushed to with no pause
// as long frees nothing until one comes. A push that writes nothing within
// BlobGrace of its manifest, as one whose layers are all here already, or
// one idle that long, may have them swept before its manifest is put. It
// then fails with MANIFEST_BLOB_UNKNOWN, and a retry uploads them again.
const BlobGrace = time.Hour

// UploadGrace is how long an unfinished upload is kept after its last write.
const UploadGrace = 24 * time.Hour

// Files is the folder the registry keeps everything in; paths are
// slash-separated and relative. A call that fails as the folder can't be
// reached through Files any more fails with an error that wraps
// ErrUnavailable.
type Files interface {
	// Stat answers fs.ErrNotExist when name is absent.
	Stat(name string) (fs.FileInfo, error)
	Open(name string) (ReadFile, error)
	// Create makes name's parent folders, and fails if name exists.
	Create(name string) (WriteFile, error)
	// Append opens an existing file to add to its end.
	Append(name string) (WriteFile, error)
	// Rename replaces to, making its parent folders. The new name is durable
	// when it returns: the folder is synced.
	Rename(from, to string) error
	// Remove removes a file or an empty folder.
	Remove(name string) error
	ReadDir(name string) ([]fs.DirEntry, error)
}

// ReadFile is a file of Files open to read.
type ReadFile interface {
	io.ReaderAt
	io.Closer
	Size() int64
}

// WriteFile is a file of Files open to write.
type WriteFile interface {
	io.Writer
	Sync() error
	Close() error
}

// Server serves the registry kept in its Files.
type Server struct {
	files Files
	clock clock.Clock
	log   *slog.Logger

	// named is held to read by the calls that change what is named, finishing
	// an upload, putting a manifest and deleting one, and to write by Sweep,
	// so Sweep never deletes what such a call has just found present.
	named sync.RWMutex
	// uploads let one call at a time change an upload.
	uploads uploadLocks
}

// New returns the Server of the registry kept in files, which ages what
// nothing names by clock and logs the failures it answers 500 to log.
func New(files Files, clock clock.Clock, log *slog.Logger) *Server {
	return &Server{files: files, clock: clock, log: log, uploads: uploadLocks{locks: map[upload]*uploadLock{}}}
}

// A handler answers one call to a route, for the repository and the
// reference (a digest, a tag or an upload) its path names.
type handler func(s *Server, w http.ResponseWriter, r *http.Request, repo repository, ref string) error

// routes are the paths under /v2/ that name a repository, the first match
// taken. The name may itself hold "/", so each pattern is anchored at its end.
var routes = []struct {
	path     *regexp.Regexp
	handlers map[string]handler
}{
	{regexp.MustCompile(`^/v2/(.+)/tags/list$`), map[string]handler{
		http.MethodGet: (*Server).listTags,
	}},
	{regexp.MustCompile(`^/v2/(.+)/manifests/([^/]+)$`), map[string]handler{
		http.MethodGet:    (*Server).getManifest,
		http.MethodHead:   (*Server).getManifest,
		http.MethodPut:    (*Server).putManifest,
		http.MethodDelete: (*Server).deleteManifest,
	}},
	{regexp.MustCompile(`^/v2/(.+)/blobs/uploads/$`), map[string]handler{
		http.MethodPost: (*Server).startUpload,
	}},
	{regexp.MustCompile(`^/v2/(.+)/blobs/uploads/([^/]+)$`), map[string]handler{
		http.MethodGet:    (*Server).uploadStatus,
		http.MethodPatch:  (*Server).patchUpload,
		http.MethodPut:    (*Server).finishUpload,
		http.MethodDelete: (*Server).cancelUpload,
	}},
	{regexp.MustCompile(`^/v2/(.+)/blobs/([^/]+)$`), map[string]handler{
		http.MethodGet:  (*Server).getBlob,
		http.MethodHead: (*Server).getBlob,
	}},
}

// ErrUnavailable, wrapped in the error of a call of Files, says the folder
// can't be reached through it any more, as when another server serves it
// now; wrapped in the read error of a call's body, that the server stops:
// the client is answered 503 UNAVAILABLE, and retries.
var ErrUnavailable = errors.New("the registry's folder can't be reached here any more")

// ServeHTTP serves /v2/..., answering every failure with the protocol's
// error. A failure the protocol has no code for is logged, and answered 500
// saying only "internal error", as the daemon answers its own: the client
// learns nothing of the node. These are no failures of the registry's, and
// are logged at Info, their answers too saying nothing of the node:
//   - a folder that can't be reached any more (ErrUnavailable), answered
//     503;
//   - a body that can't be read (bodyError), its client's, answered 400.
//
// A full disk (ENOSPC) is logged at Warn, whatever the answer, which is 413
// unless the folder can't be reached either. The distribution spec has no
// code for it: BLOB_UPLOAD_INVALID says the upload can't go on. 413 says the
// server can't take what was sent, and is a 4xx: Podman's and Docker's
// clients show the message of a 4xx alone.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Docker's client reads it to know it talks to a version 2 registry.
	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	r.Body = clientBody{r.Body}
	err := s.route(w, r)
	if err == nil {
		return
	}
	full := errors.Is(err, syscall.ENOSPC)
	if full {
		s.log.Warn("the registry's disk is full", "method", r.Method, "path", r.URL.Path, "err", err)
	}
	var pe *protocolError
	var be *bodyError
	switch {
	case errors.As(err, &pe):
	case errors.Is(err, ErrUnavailable):
		s.log.Info("a registry call was answered unavailable", "method", r.Method, "path", r.URL.Path, "err", err)
		pe = &protocolError{http.StatusServiceUnavailable, CodeUnavailable, "the registry can't be reached here now: try again"}
	case full:
		pe = &protocolError{http.StatusRequestEntityTooLarge, codeBlobUploadInvalid, "no space on the node in charge"}
	case errors.As(err, &be):
		s.log.Info("a registry call's body was cut short", "method", r.Method, "path", r.URL.Path, "err", be.err)
		// SIZE_INVALID, as the body is shorter than its client said it is.
		pe = &protocolError{http.StatusBadRequest, codeSizeInvalid, "the call's body was cut short"}
	default:
		s.log.Error("registry call failed", "method", r.Method, "path", r.URL.Path, "err", err)
		pe = &protocolError{http.StatusInternalServerError, CodeUnknown, "internal error"}
	}
	WriteError(w, pe.status, pe.code, pe.message)
}

// clientBody is a call's body, whose read failures are its client's
// (bodyError): its client went away, or sent the body wrong. One that
// fails unavailable (ErrUnavailable), as the server stops, isn't.
type clientBody struct{ io.ReadCloser }

func (b clientBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && !errors.Is(err, ErrUnavailable) {
		err = &bodyError{err}
	}
	return n, err
}

// bodyError is a failure to read a call's body.
type bodyError struct{ err error }

func (e *bodyError) Error() string { return "the call's body was cut short: " + e.err.Error() }
func (e *bodyError) Unwrap() error { return e.err }

// WriteError answers status with the protocol's error of code and message:
// the answer of every failure, and of a caller that answers for the
// registry, as while no server serves it (CodeUnavailable), or to a call it
// refuses (CodeUnauthorized).
func WriteError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorsBody{[]errorEntry{{code, message}}})
}

// route runs the handler of r's path and method.
func (s *Server) route(w http.ResponseWriter, r *http.Request) error {
	p := r.URL.Path
	switch p {
	case "/v2/":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			return methodNotAllowed(r)
		}
		writeJSON(w, http.StatusOK, struct{}{})
		return nil
	case "/v2/_catalog":
		if r.Method != http.MethodGet {
			return methodNotAllowed(r)
		}
		return s.catalog(w)
	}
	for _, rt := range routes {
		m := rt.path.FindStringSubmatch(p)
		if m == nil {
			continue
		}
		h, ok := rt.handlers[r.Method]
		if !ok {
			return methodNotAllowed(r)
		}
		repo, err := parseName(m[1])
		if err != nil {
			return err
		}
		ref := ""
		if len(m) > 2 {
			ref = m[2]
		}
		return h(s, w, r, repo, ref)
	}
	return fail(http.StatusNotFound, CodeUnsupported, "no call of the registry is at %s", p)
}

func methodNotAllowed(r *http.Request) error {
	return fail(http.StatusMethodNotAllowed, CodeUnsupported, "%s isn't a call of %s", r.Method, r.URL.Path)
}

// The protocol's error codes this server answers with, beside the ones a
// caller that answers for it answers with too (CodeUnavailable and the
// others below).
const (
	codeBlobUnknown         = "BLOB_UNKNOWN"
	codeBlobUploadInvalid   = "BLOB_UPLOAD_INVALID"
	codeBlobUploadUnknown   = "BLOB_UPLOAD_UNKNOWN"
	codeDigestInvalid       = "DIGEST_INVALID"
	codeManifestBlobUnknown = "MANIFEST_BLOB_UNKNOWN"
	codeManifestInvalid     = "MANIFEST_INVALID"
	codeManifestUnknown     = "MANIFEST_UNKNOWN"
	codeNameInvalid         = "NAME_INVALID"
	codeNameUnknown         = "NAME_UNKNOWN"
	codeSizeInvalid         = "SIZE_INVALID"
)

// The codes a caller that answers for the registry answers with too:
//   - CodeUnavailable, the CNCF registry's, for a registry that can't serve
//     for now, answered 503: while no server serves it, or its folder can't
//     be reached (ErrUnavailable);
//   - CodeUnauthorized, for a call refused for want of credentials,
//     answered 401;
//   - CodeDenied, for a call refused whatever credentials it carries,
//     answered 403;
//   - CodeUnsupported, for a call of a path or a method that isn't served
//     there, answered 404 or 405;
//   - CodeTooManyRequests, for a call refused while its caller waits
//     after a failed login, answered 429;
//   - CodeUnknown, the CNCF registry's, for a failure the OCI distribution
//     spec has no code for, answered 500.
const (
	CodeUnavailable     = "UNAVAILABLE"
	CodeUnauthorized    = "UNAUTHORIZED"
	CodeDenied          = "DENIED"
	CodeUnsupported     = "UNSUPPORTED"
	CodeTooManyRequests = "TOOMANYREQUESTS"
	CodeUnknown         = "UNKNOWN"
)

// protocolError is a failure the protocol has a code for, which the client
// is told.
type protocolError struct {
	status  int
	code    string
	message string
}

func (e *protocolError) Error() string { return e.code + ": " + e.message }

// fail is the protocol error of code, answered with status.
func fail(status int, code, format string, args ...any) error {
	return &protocolError{status, code, fmt.Sprintf(format, args...)}
}

// errorsBody is the protocol's JSON for an error.
type errorsBody struct {
	Errors []errorEntry `json:"errors"`
}

type errorEntry struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// created answers 201 for what is now at location, of digest d.
func created(w http.ResponseWriter, location string, d digest) {
	h := w.Header()
	h.Set("Location", location)
	h.Set("Docker-Content-Digest", string(d))
	h.Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
}

// writeJSON answers status with v as JSON. It writes only the server's own
// types, which always encode, and a client gone away can't be answered.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// repository is a repository's checked name, and its folder.
type repository struct {
	name string
	dir  string
}

// The folders of the layout.
const (
	// blobsDir holds every blob and every manifest's bytes, by digest.
	blobsDir = "blobs/sha256"
	// repositoriesDir holds a folder for each repository.
	repositoriesDir = "repositories"
	// uploadsDir holds the uploads under way, by id.
	uploadsDir = "uploads"
)

// namePattern is the distribution spec's grammar of a repository's name.
var namePattern = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)

// maxName is the longest name taken: a name is one folder's name, and a file
// system takes no longer one.
const maxName = 255

// CheckName returns an error unless name is a repository's name, by the
// distribution spec's grammar, of at most maxName bytes.
func CheckName(name string) error {
	if len(name) > maxName || !namePattern.MatchString(name) {
		return fmt.Errorf("%q isn't a repository's name", name)
	}
	return nil
}

func parseName(name string) (repository, error) {
	if err := CheckName(name); err != nil {
		return repository{}, fail(http.StatusBadRequest, codeNameInvalid, "%v", err)
	}
	return repository{name: name, dir: repositoriesDir + "/" + strings.ReplaceAll(name, "/", "+")}, nil
}

// apiPath is the path, in the protocol, of rest in r. A Location is a path
// alone: the client may reach these services through another node.
func (r repository) apiPath(rest string) string { return "/v2/" + r.name + "/" + rest }

func (r repository) tagsDir() string              { return r.dir + "/tags" }
func (r repository) tagFile(tag string) string    { return r.tagsDir() + "/" + tag }
func (r repository) manifestsDir() string         { return r.dir + "/manifests/sha256" }
func (r repository) manifestLink(d digest) string { return r.manifestsDir() + "/" + d.hex() }

// digest is a checked sha256 digest: "sha256:" and 64 lowercase hex digits.
type digest string

var digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// CheckDigest returns an error unless s is a sha256 digest.
func CheckDigest(s string) error {
	if !digestPattern.MatchString(s) {
		return fmt.Errorf("%q isn't a sha256 digest", s)
	}
	return nil
}

// parseDigest checks s is a digest, and answers DIGEST_INVALID if it isn't.
func parseDigest(s string) (digest, error) {
	if err := CheckDigest(s); err != nil {
		return "", fail(http.StatusBadRequest, codeDigestInvalid, "%v", err)
	}
	return digest(s), nil
}

// algorithm is the one algorithm of every digest, as a digest spells it.
const algorithm = "sha256:"

func (d digest) hex() string { return string(d)[len(algorithm):] }

// sumDigest is the digest of the sha256 sum.
func sumDigest(sum []byte) digest { return digest(algorithm + hex.EncodeToString(sum)) }

// digestOfHex is the digest a file of a folder of digests, named by its hex
// digits, stands for. A temporary file stands for none.
func digestOfHex(name string) (digest, bool) {
	d := digest(algorithm + name)
	return d, digestPattern.MatchString(string(d))
}

func blobFile(d digest) string { return blobsDir + "/" + d.hex() }

// tempName is a temporary name for name. Its random part holds "~", which no
// tag, digest, upload id or repository name holds, so no temporary file is
// ever taken for a file of the layout.
func tempName(name string) string { return name + ".tmp-~" + rand.Text() }

// writeFile writes data to name under a temporary name, syncs it and renames
// it into place. A temporary file a failure leaves is the sweep's to delete.
func (s *Server) writeFile(name string, data []byte) error {
	tmp := tempName(name)
	f, err := s.files.Create(tmp)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return s.files.Rename(tmp, name)
}

// readFile reads all of the small file name: a tag, a manifest's link, or a
// manifest's bytes.
func (s *Server) readFile(name string) ([]byte, error) {
	f, err := s.files.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b := make([]byte, f.Size())
	if _, err := io.ReadFull(io.NewSectionReader(f, 0, f.Size()), b); err != nil {
		return nil, fmt.Errorf("reading %s: %w", name, err)
	}
	return b, nil
}

// readDirNames lists the names in the folder name, none when it is absent.
func (s *Server) readDirNames(name string) ([]string, error) {
	entries, err := s.files.ReadDir(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	return names, nil
}
