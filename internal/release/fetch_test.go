package release_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/release/releasetest"
)

var archiveName = release.ArchiveName(releasetest.System)

// manifestOf is the manifest of a made-up release, but for its archives.
func manifestOf(version string) release.Manifest {
	return release.Manifest{Version: version, Oldest: "v0.1.0", DataLevel: 1}
}

// served is a server with the release v0.2.0.
func served(t *testing.T) *releasetest.Server {
	t.Helper()
	s := releasetest.New(t)
	s.Publish(t, manifestOf("v0.2.0"), "the archive")
	return s
}

// The newest release and a named one are each found by their manifest and
// signature alone, with a User-Agent that says nothing more than homestead.
func TestFetchManifest(t *testing.T) {
	s := served(t)
	s.Publish(t, manifestOf("v0.3.0"), "the next archive")
	if m, err := s.Fetcher().Latest(t.Context()); err != nil || m.Version != "v0.3.0" {
		t.Errorf("Latest = %q, %v, want v0.3.0", m.Version, err)
	}
	if m, err := s.Fetcher().Release(t.Context(), "v0.2.0"); err != nil || m.Version != "v0.2.0" {
		t.Errorf("Release(v0.2.0) = %q, %v", m.Version, err)
	}
	requests := s.Requests()
	if len(requests) == 0 || releasetest.Archives(requests) != 0 {
		t.Errorf("%d requests, of which %d for an archive", len(requests), releasetest.Archives(requests))
	}
	for _, r := range requests {
		if agent := r.UserAgent(); agent != "homestead" {
			t.Errorf("a request's User-Agent is %q", agent)
		}
	}
}

func TestFetchManifestRefuses(t *testing.T) {
	s := releasetest.New(t)
	if _, err := s.Fetcher().Latest(t.Context()); !errors.Is(err, release.ErrNoRelease) {
		t.Errorf("Latest with none = %v, want ErrNoRelease", err)
	}
	s.PublishAs(t, "v0.3.0", manifestOf("v0.2.0"), "a")
	s.Publish(t, manifestOf("v0.4.0"), "a")
	s.Change("v0.4.0", release.SignatureName, []byte("no signature"))
	s.Publish(t, manifestOf("v0.5.0"), "a")
	s.Change("v0.5.0", release.ManifestName, make([]byte, release.MaxManifest+1))
	for version, want := range map[string]string{
		"v0.9.0":                             "no such release",
		"v0.3.0":                             "v0.3.0 holds v0.2.0",
		"v0.4.0":                             "not signed by Homestead's release key",
		"v0.5.0":                             "release.json is too large",
		"../../elsewhere":                    "can't read the version",
		"v0.2":                               "can't read the version",
		"v0.2.0-" + strings.Repeat("a", 200): "the version is too long",
	} {
		if m, err := s.Fetcher().Release(t.Context(), version); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Release(%q) = %q, %v; want %q", version, m.Version, err, want)
		}
	}
	s.Fail(errors.New("no route to host"))
	_, err := s.Fetcher().Latest(t.Context())
	if !errors.Is(err, release.ErrUnreachable) || err.Error() != "can't reach the releases: no route to host" {
		t.Errorf("Latest with no way there = %v, want ErrUnreachable, and no URL", err)
	}
}

// staged is what the stage folder under dataDir holds, by name.
func staged(t *testing.T, dataDir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	entries, err := os.ReadDir(release.StageDir(dataDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	for _, e := range entries {
		body, err := os.ReadFile(filepath.Join(release.StageDir(dataDir), e.Name()))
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
	s, dir := served(t), t.TempDir()
	stage := release.StageDir(dir)
	if err := os.Mkdir(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "left"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Fetcher().Stage(t.Context(), "v0.2.0", releasetest.System, dir); err != nil {
		t.Fatal(err)
	}
	files := staged(t, dir)
	if len(files) != 3 || files[archiveName] != "the archive" {
		t.Errorf("staged %v", files)
	}
	if _, err := s.Fetcher().Verify([]byte(files[release.ManifestName]), []byte(files[release.SignatureName])); err != nil {
		t.Error(err)
	}
	if info, err := os.Stat(stage); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the stage folder: %v, %v", info, err)
	}
	if there, err := release.Staged(dir); err != nil || !there {
		t.Errorf("Staged = %v, %v, want true", there, err)
	}
	if err := release.ClearStage(dir); err != nil || len(staged(t, dir)) != 0 {
		t.Errorf("ClearStage = %v, leaving %v", err, staged(t, dir))
	}
	if there, err := release.Staged(dir); err != nil || there {
		t.Errorf("Staged once it is cleared = %v, %v, want false", there, err)
	}
	if err := release.ClearStage(dir); err != nil {
		t.Errorf("ClearStage of nothing = %v", err)
	}
}

// A stage that fails says why in a few words, and leaves nothing.
func TestStageThatFails(t *testing.T) {
	s, dir := served(t), t.TempDir()
	s.Publish(t, manifestOf("v0.3.0"), "the archive")
	s.Change("v0.3.0", archiveName, []byte("another one"))
	for name, tc := range map[string]struct {
		version, system, dir, want string
		archives                   int
	}{
		"a damaged archive": {"v0.3.0", releasetest.System, dir, archiveName + " is damaged", 1},
		"no archive for it": {"v0.2.0", "plan9-arm", dir, "v0.2.0 has no homestead-plan9-arm.tar.gz", 0},
		"no such release":   {"v0.9.0", releasetest.System, dir, "no such release", 0},
		"nowhere to put it": {"v0.2.0", releasetest.System, filepath.Join(dir, "missing"), "can't store the release: no such file or directory", 0},
	} {
		s.Requests()
		err := s.Fetcher().Stage(t.Context(), tc.version, tc.system, tc.dir)
		if err == nil || err.Error() != tc.want || len(staged(t, dir)) != 0 {
			t.Errorf("%s: Stage = %v, leaving %v; want %q", name, err, staged(t, dir), tc.want)
		}
		if got := releasetest.Archives(s.Requests()); got != tc.archives {
			t.Errorf("%s: %d archives were asked for, want %d", name, got, tc.archives)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.Fetcher().Stage(ctx, "v0.2.0", releasetest.System, dir); !errors.Is(err, context.Canceled) || len(staged(t, dir)) != 0 {
		t.Errorf("Stage with a context that ended = %v, leaving %v", err, staged(t, dir))
	}
}

// roundTrip is an http.RoundTripper that is a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// cutShort is an answer's body whose connection ends midway. It calls reading
// before each read.
type cutShort struct {
	io.Reader
	reading func()
}

func (b cutShort) Read(p []byte) (int, error) {
	b.reading()
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func (cutShort) Close() error { return nil }

// A download cut short is an error that says so, and leaves nothing. While it
// ran, nothing was there that homestead-fix takes for a release.
func TestStageCutShort(t *testing.T) {
	s, dir := served(t), t.TempDir()
	reads := 0
	reading := func() {
		reads++
		for _, name := range []string{release.ManifestName, archiveName} {
			if _, err := os.Stat(filepath.Join(release.StageDir(dir), name)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s while the archive comes: %v", name, err)
			}
		}
	}
	f := s.Fetcher()
	f.Client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		resp, err := s.RoundTrip(r)
		if err == nil && strings.HasSuffix(r.URL.Path, ".tar.gz") {
			resp.Body = cutShort{resp.Body, reading}
		}
		return resp, err
	})}
	err := f.Stage(t.Context(), "v0.2.0", releasetest.System, dir)
	if !errors.Is(err, io.ErrUnexpectedEOF) || !errors.Is(err, release.ErrUnreachable) || len(staged(t, dir)) != 0 {
		t.Errorf("Stage = %v, leaving %v", err, staged(t, dir))
	}
	if reads == 0 {
		t.Error("the archive wasn't read")
	}
}
