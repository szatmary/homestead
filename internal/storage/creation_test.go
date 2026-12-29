package storage

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/nodefiles"
)

// The creations of the containers these tests claim folders for: an
// earlier one, and the one made again under its name.
var (
	earlier = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	later   = time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
)

// wantMark fails the test unless dir is marked with created.
func wantMark(t *testing.T, dir string, created time.Time) {
	t.Helper()
	marked, ok, err := creationOf(dir)
	if err != nil || !ok || !marked.Equal(created) {
		t.Errorf("%s is marked %v (%v, %v), want %v", dir, marked, ok, err, created)
	}
}

// A container's folders are made marked with its creation, and kept: an
// earlier creation's, kept as it was removed, are taken, marked anew; but
// an earlier creation's marked for deletion make the container wait.
func TestClaimFolders(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "app1")
	if got, err := ClaimFolders(dir, earlier, nil); err != nil || got != Claimed {
		t.Fatalf("the first claim = %v, %v; want Claimed", got, err)
	}
	wantMark(t, dir, earlier)
	if got, err := ClaimFolders(dir, earlier, nil); err != nil || got != Claimed {
		t.Errorf("a claim of the same creation = %v, %v; want Claimed", got, err)
	}
	if got, err := ClaimFolders(dir, later, []time.Time{earlier}); err != nil || got != ClaimWaits {
		t.Errorf("a claim with the earlier creation's folders marked for deletion = %v, %v; want ClaimWaits", got, err)
	}
	wantMark(t, dir, earlier)
	if got, err := ClaimFolders(dir, later, nil); err != nil || got != ClaimedKept {
		t.Errorf("a claim of the earlier creation's folders, kept = %v, %v; want ClaimedKept", got, err)
	}
	wantMark(t, dir, later)
}

// A folder whose mark won't parse is an error naming the folder.
func TestClaimFoldersNamesAMarkItCantRead(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "app1")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, creationMark), []byte("yesterday"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ClaimFolders(dir, earlier, nil); err == nil || !strings.Contains(err.Error(), dir) {
		t.Errorf("a claim of a folder whose mark won't parse = %v, want an error naming %s", err, dir)
	}
}

// The copies of a container's Cluster folders made anew drop the log left
// beside them, of an earlier creation's copies: its positions are of no
// copy there.
func TestClaimClusterCopiesDropsALogLeftBehind(t *testing.T) {
	data := t.TempDir()
	stale := filepath.Join(nodefiles.ClusterLogDir(data, "app1"), "stale")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := ClaimClusterCopies(data, "app1", later, nil); err != nil || got != Claimed {
		t.Fatalf("ClaimClusterCopies = %v, %v; want Claimed", got, err)
	}
	if _, err := os.Lstat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the log left behind is still there (%v)", err)
	}
	wantMark(t, nodefiles.ClusterFoldersDir(data, "app1"), later)
}

// A node's copies of a container's Cluster folders, and their logs, are
// deleted if they are of a creation erased, a read-only folder in them
// included, as ClusterCopiesErased tells beforehand; those of another
// creation stay.
func TestEraseClusterCopies(t *testing.T) {
	data := t.TempDir()
	wantErased := func(erased []time.Time, want bool) {
		t.Helper()
		if got, err := ClusterCopiesErased(data, "app1", erased); err != nil || got != want {
			t.Fatalf("ClusterCopiesErased(%v) = %v, %v; want %v", erased, got, err, want)
		}
	}
	wantErased([]time.Time{earlier}, false) // none there yet
	if _, err := ClaimClusterCopies(data, "app1", earlier, nil); err != nil {
		t.Fatal(err)
	}
	readOnly := filepath.Join(nodefiles.ClusterFolder(data, "app1", "/data"), "kept")
	logs := filepath.Join(nodefiles.ClusterLogDir(data, "app1"), "data")
	for _, dir := range []string{readOnly, logs} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Dir(readOnly), 0o500); err != nil {
		t.Fatal(err)
	}

	wantErased([]time.Time{later}, false)
	if deleted, err := EraseClusterCopies(data, "app1", []time.Time{later}); err != nil || deleted {
		t.Fatalf("erasing another creation = %v, %v; want nothing deleted", deleted, err)
	}
	for _, dir := range []string{readOnly, logs} {
		if _, err := os.Lstat(dir); err != nil {
			t.Errorf("%s, of a creation not erased: %v, want it kept", dir, err)
		}
	}
	wantErased([]time.Time{later, earlier}, true)
	if deleted, err := EraseClusterCopies(data, "app1", []time.Time{later, earlier}); err != nil || !deleted {
		t.Fatalf("erasing the copies' creation = %v, %v; want them deleted", deleted, err)
	}
	for _, dir := range []string{nodefiles.ClusterFoldersDir(data, "app1"), nodefiles.ClusterLogDir(data, "app1")} {
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s, of the creation erased, is still there (%v)", dir, err)
		}
	}
	wantErased([]time.Time{later, earlier}, false)
}
