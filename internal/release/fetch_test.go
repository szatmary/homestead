package release

import (
	"context"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const testSystem = "linux-arm64"

// releaseServer serves releases as GitHub does: each one's files under
// download/TAG/, and the newest's under latest/download/, which redirects.
type releaseServer struct {
	*httptest.Server
	key *mldsa.PrivateKey

	mu     sync.Mutex
	files  map[string][]byte // by path
	latest string
	asked  []string // the paths asked for, in order
	agents []string // the User-Agents that asked
}

func newReleaseServer(t *testing.T) *releaseServer {
	t.Helper()
	s := &releaseServer{key: newKey(t), files: map[string][]byte{}}
	s.Server = httptest.NewServer(s)
	t.Cleanup(s.Close)
	return s
}

func (s *releaseServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked, s.agents = append(s.asked, r.URL.Path), append(s.agents, r.UserAgent())
	if name, ok := strings.CutPrefix(r.URL.Path, "/latest/download/"); ok && s.latest != "" {
		http.Redirect(w, r, "/download/"+s.latest+"/"+name, http.StatusFound)
		return
	}
	body, ok := s.files[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Write(body)
}

// publish puts the release version on the server under tag, as its newest,
// with archive as its archive for testSystem.
func (s *releaseServer) publish(t *testing.T, tag, version string, archive []byte) {
	t.Helper()
	sum := sha256.Sum256(archive)
	manifest, err := Manifest{
		Version: version, Oldest: "v0.1.0", DataLevel: 1,
		Archives: map[string]string{ArchiveName(testSystem): hex.EncodeToString(sum[:])},
	}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := Sign(s.key, manifest)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.latest = tag
	for name, body := range map[string][]byte{ManifestName: manifest, SignatureName: sig, ArchiveName(testSystem): archive} {
		s.files["/download/"+tag+"/"+name] = body
	}
}

// change replaces the file name of the release tag.
func (s *releaseServer) change(tag, name string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files["/download/"+tag+"/"+name] = body
}

func (s *releaseServer) fetcher() *Fetcher {
	return &Fetcher{Client: s.Client(), BaseURL: s.URL, Verify: Keys{s.key.PublicKey()}.Verify}
}

// The newest release and a named one are each found by their manifest and
// signature alone, with a User-Agent that says nothing more than homestead.
func TestFetchManifest(t *testing.T) {
	s := newReleaseServer(t)
	s.publish(t, "v0.2.0", "v0.2.0", []byte("old"))
	s.publish(t, "v0.3.0", "v0.3.0", []byte("new"))
	if m, err := s.fetcher().Latest(t.Context()); err != nil || m.Version != "v0.3.0" {
		t.Errorf("Latest = %q, %v, want v0.3.0", m.Version, err)
	}
	if m, err := s.fetcher().Release(t.Context(), "v0.2.0"); err != nil || m.Version != "v0.2.0" {
		t.Errorf("Release(v0.2.0) = %q, %v", m.Version, err)
	}
	for _, path := range s.asked {
		if strings.HasSuffix(path, ".tar.gz") {
			t.Errorf("asked for %s", path)
		}
	}
	for _, agent := range s.agents {
		if agent != "homestead" {
			t.Errorf("a request's User-Agent is %q", agent)
		}
	}
}

func TestFetchManifestRefuses(t *testing.T) {
	s := newReleaseServer(t)
	if _, err := s.fetcher().Latest(t.Context()); !errors.Is(err, ErrNoRelease) {
		t.Errorf("Latest with none = %v, want ErrNoRelease", err)
	}
	s.publish(t, "v0.2.0", "v0.2.0", []byte("a"))
	s.publish(t, "v0.3.0", "v0.2.0", []byte("a")) // another's manifest under its tag
	s.publish(t, "v0.4.0", "v0.4.0", []byte("a"))
	s.change("v0.4.0", SignatureName, []byte("no signature"))
	s.publish(t, "v0.5.0", "v0.5.0", []byte("a"))
	s.change("v0.5.0", ManifestName, make([]byte, MaxManifest+1))
	for version, want := range map[string]string{
		"v0.9.0":                             "no such release",
		"v0.3.0":                             "v0.3.0 holds v0.2.0",
		"v0.4.0":                             "not signed by Homestead's release key",
		"v0.5.0":                             "release.json is too large",
		"../../elsewhere":                    "can't read the version",
		"v0.2":                               "can't read the version",
		"v0.2.0-" + strings.Repeat("a", 200): "the version is too long",
	} {
		if m, err := s.fetcher().Release(t.Context(), version); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Release(%q) = %q, %v; want %q", version, m.Version, err, want)
		}
	}
	s.Close()
	_, err := s.fetcher().Latest(t.Context())
	if !errors.Is(err, ErrUnreachable) || strings.Contains(err.Error(), "http") {
		t.Errorf("Latest with no server = %v, want ErrUnreachable, and no URL", err)
	}
}

// staged is what the stage folder under dataDir holds, by name.
func staged(t *testing.T, dataDir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	entries, err := os.ReadDir(StageDir(dataDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	for _, e := range entries {
		body, err := os.ReadFile(filepath.Join(StageDir(dataDir), e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[e.Name()] = string(body)
	}
	return files
}

// Stage leaves the three files that homestead-fix reads and nothing else, in a
// folder of the daemon's alone, whatever an earlier one left.
func TestStage(t *testing.T) {
	s := newReleaseServer(t)
	s.publish(t, "v0.2.0", "v0.2.0", []byte("the archive"))
	dir := t.TempDir()
	if err := os.Mkdir(StageDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(StageDir(dir), "left"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.fetcher().Stage(t.Context(), "v0.2.0", testSystem, dir); err != nil {
		t.Fatal(err)
	}
	files := staged(t, dir)
	if len(files) != 3 || files[ArchiveName(testSystem)] != "the archive" {
		t.Errorf("staged %v", files)
	}
	if _, err := s.fetcher().Verify([]byte(files[ManifestName]), []byte(files[SignatureName])); err != nil {
		t.Error(err)
	}
	if info, err := os.Stat(StageDir(dir)); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the stage folder is %v, %v", info.Mode(), err)
	}
	if err := ClearStage(dir); err != nil || len(staged(t, dir)) != 0 {
		t.Errorf("ClearStage = %v, leaving %v", err, staged(t, dir))
	}
	if err := ClearStage(dir); err != nil {
		t.Errorf("ClearStage of nothing = %v", err)
	}
}

// While the archive comes, no release.json is there; and a stage that fails
// leaves nothing at all.
func TestStageThatFails(t *testing.T) {
	s := newReleaseServer(t)
	s.publish(t, "v0.2.0", "v0.2.0", []byte("the archive"))
	s.change("v0.2.0", ArchiveName(testSystem), []byte("another one"))
	dir := t.TempDir()
	for name, tc := range map[string]struct {
		version, system, want string
	}{
		"a damaged archive": {"v0.2.0", testSystem, "homestead-linux-arm64.tar.gz is damaged"},
		"no archive for it": {"v0.2.0", "plan9-arm", "v0.2.0 has no homestead-plan9-arm.tar.gz"},
		"no such release":   {"v0.9.0", testSystem, "no such release"},
	} {
		err := s.fetcher().Stage(t.Context(), tc.version, tc.system, dir)
		if err == nil || err.Error() != tc.want || len(staged(t, dir)) != 0 {
			t.Errorf("%s: Stage = %v, leaving %v; want %q", name, err, staged(t, dir), tc.want)
		}
	}
	if slices.Contains(s.asked, "/download/v0.9.0/"+ArchiveName(testSystem)) {
		t.Error("the archive of a release that doesn't verify was asked for")
	}
}

// roundTrip is a RoundTripper that is a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// body is a response's body: it reads r, calling reading first.
type body struct {
	io.Reader
	reading func()
}

func (b body) Read(p []byte) (int, error) { b.reading(); return b.Reader.Read(p) }
func (body) Close() error                 { return nil }

// A download cut short is an error that says so, and leaves nothing. Nothing
// that homestead-fix takes for a release was there while it ran.
func TestStageCutShort(t *testing.T) {
	s := newReleaseServer(t)
	s.publish(t, "v0.2.0", "v0.2.0", []byte("the archive"))
	dir := t.TempDir()
	f := s.fetcher()
	next, seen := f.Client.Transport, 0
	f.Client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, ".tar.gz") {
			return next.RoundTrip(r)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: body{
			io.MultiReader(strings.NewReader("the ar"), errorReader{io.ErrUnexpectedEOF}),
			func() {
				seen++
				if _, err := os.Stat(filepath.Join(StageDir(dir), ManifestName)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("release.json while the archive comes: %v", err)
				}
				if _, err := os.Stat(filepath.Join(StageDir(dir), ArchiveName(testSystem))); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("the archive by its own name while it comes: %v", err)
				}
			},
		}, Request: r}, nil
	})}
	err := f.Stage(t.Context(), "v0.2.0", testSystem, dir)
	if !errors.Is(err, io.ErrUnexpectedEOF) || !errors.Is(err, ErrUnreachable) || len(staged(t, dir)) != 0 {
		t.Errorf("Stage = %v, leaving %v", err, staged(t, dir))
	}
	if seen == 0 {
		t.Error("the archive wasn't read")
	}
}

type errorReader struct{ err error }

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }

// A disk that can't take the release is an error in a few words, with no path.
func TestStageNowhere(t *testing.T) {
	s := newReleaseServer(t)
	s.publish(t, "v0.2.0", "v0.2.0", []byte("the archive"))
	err := s.fetcher().Stage(t.Context(), "v0.2.0", testSystem, filepath.Join(t.TempDir(), "missing"))
	if err == nil || err.Error() != "can't store the release: no such file or directory" {
		t.Errorf("Stage = %v", err)
	}
}

func TestStageEnds(t *testing.T) {
	s := newReleaseServer(t)
	s.publish(t, "v0.2.0", "v0.2.0", []byte("the archive"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dir := t.TempDir()
	if err := s.fetcher().Stage(ctx, "v0.2.0", testSystem, dir); !errors.Is(err, context.Canceled) || len(staged(t, dir)) != 0 {
		t.Errorf("Stage = %v, leaving %v", err, staged(t, dir))
	}
}
