// Package releasetest serves made-up releases of Homestead to tests, signed
// with a key of their own.
package releasetest

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/szatmary/homestead/internal/release"
)

// System is the system that the tests run on, as OS-ARCH, which each release
// has an archive for.
const System = runtime.GOOS + "-" + runtime.GOARCH

// Server serves releases as GitHub does: the files of each under
// download/TAG/, and those of the newest under latest/download/, which
// redirects. It is an http.RoundTripper, and listens nowhere.
type Server struct {
	key *mldsa.PrivateKey

	mu       sync.Mutex
	files    map[string][]byte // by path
	latest   string
	requests []*http.Request
	away     error
	hold     <-chan struct{}
}

// New returns a Server with no release.
func New(t testing.TB) *Server {
	t.Helper()
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	return &Server{key: key, files: map[string][]byte{}}
}

// Fetcher returns a Fetcher of the server's releases.
func (s *Server) Fetcher() *release.Fetcher {
	return &release.Fetcher{Client: &http.Client{Transport: s}, BaseURL: "https://releases.example", Verify: release.Keys{s.key.PublicKey()}.Verify}
}

// Publish puts the release that m describes on the server, as its newest, with
// archive as its archive for System.
func (s *Server) Publish(t testing.TB, m release.Manifest, archive string) {
	t.Helper()
	s.PublishAs(t, m.Version, m, archive)
}

// PublishAs is Publish under another tag than the release's own.
func (s *Server) PublishAs(t testing.TB, tag string, m release.Manifest, archive string) {
	t.Helper()
	sum := sha256.Sum256([]byte(archive))
	m.Archives = map[string]string{release.ArchiveName(System): hex.EncodeToString(sum[:])}
	manifest, err := m.Encode()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := release.Sign(s.key, manifest)
	if err != nil {
		t.Fatal(err)
	}
	s.Change(tag, release.ManifestName, manifest)
	s.Change(tag, release.SignatureName, sig)
	s.Change(tag, release.ArchiveName(System), []byte(archive))
	s.mu.Lock()
	defer s.mu.Unlock()
	s.latest = tag
}

// Change replaces the file name of the release tag.
func (s *Server) Change(tag, name string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files["/download/"+tag+"/"+name] = body
}

// Fail has every request fail with err; nil has them work again.
func (s *Server) Fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.away = err
}

// Hold has every archive wait for until, or for the end of its request.
func (s *Server) Hold(until <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hold = until
}

// Requests returns the requests made since the last call, in order.
func (s *Server) Requests() []*http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	requests := s.requests
	s.requests = nil
	return requests
}

// Archives returns how many of requests are for an archive.
func Archives(requests []*http.Request) int {
	return len(slices.DeleteFunc(slices.Clone(requests), func(r *http.Request) bool { return !isArchive(r) }))
}

func isArchive(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, ".tar.gz") }

// RoundTrip answers a request.
func (s *Server) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.requests = append(s.requests, r)
	path, latest, away, hold := r.URL.Path, s.latest, s.away, s.hold
	body, ok := s.files[path]
	s.mu.Unlock()
	if away != nil {
		return nil, away
	}
	if hold != nil && isArchive(r) {
		select {
		case <-hold:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	answer := func(status int, body []byte) *http.Response {
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)), Request: r}
	}
	if name, isLatest := strings.CutPrefix(path, "/latest/download/"); isLatest && latest != "" {
		resp := answer(http.StatusFound, nil)
		resp.Header.Set("Location", "/download/"+latest+"/"+name)
		return resp, nil
	}
	if !ok {
		return answer(http.StatusNotFound, nil), nil
	}
	return answer(http.StatusOK, body), nil
}

// None returns a Fetcher that finds no release, for a node in a test that
// isn't about updates.
func None() *release.Fetcher {
	return &release.Fetcher{Client: &http.Client{Transport: &Server{}}, BaseURL: "https://releases.example", Verify: release.Keys{}.Verify}
}

// Updatable is the check of a machine that can update itself: a node's in a
// test.
func Updatable(context.Context) error { return nil }
