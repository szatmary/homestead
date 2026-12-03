package nodefiles

import (
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/google/uuid"
	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// savedIdentity saves a fresh identity in a new directory.
func savedIdentity(t *testing.T) (dir string, id *Identity) {
	t.Helper()
	dir = t.TempDir()
	id, err := NewIdentity("kitchen")
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveIdentity(dir, id); err != nil {
		t.Fatal(err)
	}
	return dir, id
}

func TestIdentityRoundTrip(t *testing.T) {
	dir, id := savedIdentity(t)
	info, err := os.Stat(filepath.Join(dir, "node.key"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("node.key mode = %o, want 600", info.Mode().Perm())
	}
	got, err := LoadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != id.ID || got.Name != id.Name {
		t.Fatalf("identity = %v %q, want %v %q", got.ID, got.Name, id.ID, id.Name)
	}
	if !got.CertKey.Equal(id.CertKey) {
		t.Fatal("cert key differs after round trip")
	}
	if !got.WrapKey.Equal(id.WrapKey) {
		t.Fatal("wrap key differs after round trip")
	}
}

func TestPrivateKeysNotInNodeJSON(t *testing.T) {
	dir, id := savedIdentity(t)
	data, err := os.ReadFile(filepath.Join(dir, "node.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"id":"`+id.ID.String()+`","name":"kitchen","priority":0}` {
		t.Fatalf("node.json = %s", data)
	}
}

func TestLoadRefusesInsecureKey(t *testing.T) {
	for _, mode := range []os.FileMode{0o644, 0o640, 0o604, 0o660} {
		dir, _ := savedIdentity(t)
		keyPath := filepath.Join(dir, "node.key")
		if err := os.Chmod(keyPath, mode); err != nil {
			t.Fatal(err)
		}
		_, err := LoadIdentity(dir)
		var insecure ErrInsecure
		if !errors.As(err, &insecure) {
			t.Fatalf("mode %o: err = %v, want ErrInsecure", mode, err)
		}
		if insecure.Path != keyPath {
			t.Fatalf("mode %o: path = %q, want %q", mode, insecure.Path, keyPath)
		}
	}
}

func TestLoadAcceptsOwnerOnlyKey(t *testing.T) {
	dir, _ := savedIdentity(t)
	if err := os.Chmod(filepath.Join(dir, "node.key"), 0o400); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadIdentity(dir); err != nil {
		t.Fatal(err)
	}
}

func TestLoadNoIdentity(t *testing.T) {
	if _, err := LoadIdentity(t.TempDir()); !errors.Is(err, ErrNoIdentity) {
		t.Fatalf("err = %v, want ErrNoIdentity", err)
	}
}

func TestLoadIdentityKeyMissing(t *testing.T) {
	dir, _ := savedIdentity(t)
	if err := os.Remove(filepath.Join(dir, "node.key")); err != nil {
		t.Fatal(err)
	}
	_, err := LoadIdentity(dir)
	if err == nil || errors.Is(err, ErrNoIdentity) {
		t.Fatalf("err = %v, want a specific missing-key error", err)
	}
}

func TestLoadIdentityRejectsNonRegularKeyFile(t *testing.T) {
	for name, replace := range map[string]func(t *testing.T, keyPath string){
		"symlink": func(t *testing.T, keyPath string) {
			target := filepath.Join(t.TempDir(), "elsewhere.key")
			if err := os.Rename(keyPath, target); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, keyPath); err != nil {
				t.Fatal(err)
			}
		},
		"fifo": func(t *testing.T, keyPath string) {
			if err := os.Remove(keyPath); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(keyPath, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"directory": func(t *testing.T, keyPath string) {
			if err := os.Remove(keyPath); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(keyPath, 0o700); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, _ := savedIdentity(t)
			keyPath := filepath.Join(dir, "node.key")
			replace(t, keyPath)

			_, err := LoadIdentity(dir)
			if err == nil || !strings.Contains(err.Error(), keyPath) || !strings.Contains(err.Error(), "not a regular file") {
				t.Fatalf("err = %v, want a not-a-regular-file error naming %s", err, keyPath)
			}
		})
	}
}

func TestLoadIdentityChecksPEMBlockTypes(t *testing.T) {
	for i, wrongType := range []string{"EC PRIVATE KEY", "PUBLIC KEY"} {
		dir, _ := savedIdentity(t)
		keyPath := filepath.Join(dir, "node.key")
		data, err := os.ReadFile(keyPath)
		if err != nil {
			t.Fatal(err)
		}
		var blocks []*pem.Block
		for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
			blocks = append(blocks, block)
		}
		blocks[i].Type = wrongType
		if err := os.WriteFile(keyPath, append(pem.EncodeToMemory(blocks[0]), pem.EncodeToMemory(blocks[1])...), 0o600); err != nil {
			t.Fatal(err)
		}

		_, err = LoadIdentity(dir)
		if err == nil || !strings.Contains(err.Error(), keyPath) || !strings.Contains(err.Error(), wrongType) {
			t.Fatalf("block %d typed %q: err = %v, want an error naming %s and the type", i, wrongType, err, keyPath)
		}
	}
}

func TestSaveIdentityRefusesToOverwrite(t *testing.T) {
	dir, first := savedIdentity(t)
	second, err := NewIdentity("kitchen")
	if err != nil {
		t.Fatal(err)
	}

	if err := SaveIdentity(dir, second); err == nil || !strings.Contains(err.Error(), dir) {
		t.Fatalf("second SaveIdentity: %v, want an error naming %s", err, dir)
	}
	got, err := LoadIdentity(dir)
	if err != nil || got.ID != first.ID || !got.CertKey.Equal(first.CertKey) {
		t.Fatalf("identity after refused save = %v, %v; want the first one", got, err)
	}

	if err := WipeCluster(dir); err != nil {
		t.Fatal(err)
	}
	if err := SaveIdentity(dir, second); err != nil {
		t.Fatalf("SaveIdentity after WipeCluster: %v", err)
	}
}

func TestFailedWriteLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "members.json")
	if err := os.Mkdir(target, 0o700); err != nil { // the rename onto it fails
		t.Fatal(err)
	}

	if err := SaveMembers(dir, nil); err == nil || !strings.Contains(err.Error(), target) {
		t.Fatalf("SaveMembers = %v, want an error naming %s", err, target)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("dir entries = %v, want only the members.json directory", entries)
	}
}

func TestRemoveTempReportsLeftoverFile(t *testing.T) {
	leftover := filepath.Join(t.TempDir(), "node.key.tmp-1")
	if err := os.Mkdir(leftover, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leftover, "x"), nil, 0o600); err != nil { // a non-empty directory cannot be removed
		t.Fatal(err)
	}
	writeErr := errors.New("disk full")

	err := removeTemp(leftover, writeErr)
	if !errors.Is(err, writeErr) || !strings.Contains(err.Error(), leftover) {
		t.Fatalf("removeTemp = %v, want the write error joined with one naming %s", err, leftover)
	}
}

func TestRemoveTempDeletesFile(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "node.key.tmp-1")
	if err := os.WriteFile(tmp, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeErr := errors.New("disk full")

	if err := removeTemp(tmp, writeErr); err != writeErr {
		t.Fatalf("removeTemp = %v, want exactly the write error", err)
	}
	if _, err := os.Lstat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp file still present: %v", err)
	}
}

func TestLoadIdentityCorruptKey(t *testing.T) {
	dir, _ := savedIdentity(t)
	if err := os.WriteFile(filepath.Join(dir, "node.key"), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadIdentity(dir); err == nil {
		t.Fatal("expected error for corrupt key file")
	}
}

func TestNewIdentityIsUnique(t *testing.T) {
	a, err := NewIdentity("a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewIdentity("b")
	if err != nil {
		t.Fatal(err)
	}
	if a.ID == b.ID {
		t.Fatal("identical UUIDs")
	}
	if a.CertKey.Equal(b.CertKey) {
		t.Fatal("identical cert keys")
	}
	if a.WrapKey.Equal(b.WrapKey) {
		t.Fatal("identical wrap keys")
	}
}

func TestLocalRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := Local{ID: uuid.New(), Name: "attic", Priority: pb.Priority_PRIORITY_PREFER}
	if err := SaveLocal(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := LoadLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("local = %+v, want %+v", got, want)
	}
}

func TestCertsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if err := SaveCerts(dir, []byte("node-pem"), []byte("ca-pem")); err != nil {
		t.Fatal(err)
	}
	node, ca, err := LoadCerts(dir)
	if err != nil {
		t.Fatal(err)
	}
	if string(node) != "node-pem" || string(ca) != "ca-pem" {
		t.Fatalf("certs = %q %q", node, ca)
	}
}

func TestMembersRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := []Member{
		{ID: uuid.New(), CertPublicKey: []byte{1, 2, 3}, Approved: true, Addr: "10.0.0.2:7443"},
		{ID: uuid.New(), CertPublicKey: []byte{4, 5}, Approved: false, Addr: "10.0.0.3:7443"},
	}
	if err := SaveMembers(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := LoadMembers(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d members, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].ID != want[i].ID || string(got[i].CertPublicKey) != string(want[i].CertPublicKey) ||
			got[i].Approved != want[i].Approved || got[i].Addr != want[i].Addr {
			t.Fatalf("member %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestSavesLeaveNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	if err := SaveMembers(dir, nil); err != nil {
		t.Fatal(err)
	}
	if err := SaveMembers(dir, []Member{{ID: uuid.New()}}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "members.json" {
		t.Fatalf("dir entries = %v, want only members.json", entries)
	}
}

func TestPaths(t *testing.T) {
	if got := StorePath("/d"); got != "/d/store.db" {
		t.Fatalf("StorePath = %q", got)
	}
	if got := SocketPath("/d"); got != "/d/homestead.sock" {
		t.Fatalf("SocketPath = %q", got)
	}
}

func TestWipeClusterRemovesEverything(t *testing.T) {
	dir, _ := savedIdentity(t)
	if err := SaveCerts(dir, []byte("n"), []byte("c")); err != nil {
		t.Fatal(err)
	}
	if err := SaveMembers(dir, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(StorePath(dir), []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(SocketPath(dir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WipeCluster(dir); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "homestead.sock" {
		t.Fatalf("dir entries after wipe = %v, want only homestead.sock", entries)
	}
	if _, err := LoadIdentity(dir); !errors.Is(err, ErrNoIdentity) {
		t.Fatalf("after wipe err = %v, want ErrNoIdentity", err)
	}
}

func TestWipeClusterOnEmptyDir(t *testing.T) {
	if err := WipeCluster(t.TempDir()); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultDir(t *testing.T) {
	want := map[string]string{
		"linux":  "/var/lib/homestead",
		"darwin": "/Library/Application Support/Homestead",
	}[runtime.GOOS]
	if got := DefaultDir(); got != want {
		t.Fatalf("DefaultDir() on %s = %q, want %q", runtime.GOOS, got, want)
	}
}
