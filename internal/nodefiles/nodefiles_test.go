package nodefiles

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

func TestIdentityRoundTrip(t *testing.T) {
	dir := t.TempDir()
	id, err := NewIdentity("kitchen")
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveIdentity(dir, id); err != nil {
		t.Fatal(err)
	}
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
	dir := t.TempDir()
	id, err := NewIdentity("kitchen")
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveIdentity(dir, id); err != nil {
		t.Fatal(err)
	}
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
		dir := t.TempDir()
		id, err := NewIdentity("kitchen")
		if err != nil {
			t.Fatal(err)
		}
		if err := SaveIdentity(dir, id); err != nil {
			t.Fatal(err)
		}
		keyPath := filepath.Join(dir, "node.key")
		if err := os.Chmod(keyPath, mode); err != nil {
			t.Fatal(err)
		}
		_, err = LoadIdentity(dir)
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
	dir := t.TempDir()
	id, err := NewIdentity("kitchen")
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveIdentity(dir, id); err != nil {
		t.Fatal(err)
	}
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
	dir := t.TempDir()
	id, err := NewIdentity("kitchen")
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveIdentity(dir, id); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "node.key")); err != nil {
		t.Fatal(err)
	}
	_, err = LoadIdentity(dir)
	if err == nil || errors.Is(err, ErrNoIdentity) {
		t.Fatalf("err = %v, want a specific missing-key error", err)
	}
}

func TestLoadIdentityCorruptKey(t *testing.T) {
	dir := t.TempDir()
	id, err := NewIdentity("kitchen")
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveIdentity(dir, id); err != nil {
		t.Fatal(err)
	}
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
	dir := t.TempDir()
	id, err := NewIdentity("kitchen")
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveIdentity(dir, id); err != nil {
		t.Fatal(err)
	}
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
	if DefaultDir() == "" {
		t.Fatal("empty default dir")
	}
}
