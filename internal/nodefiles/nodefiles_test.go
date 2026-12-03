package nodefiles

import (
	"bytes"
	"crypto/ecdh"
	"crypto/hpke"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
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
	if got.WrapKey.KEM().ID() != hpke.MLKEM768X25519().ID() || !bytes.Equal(wrapKeyBytes(t, got.WrapKey), wrapKeyBytes(t, id.WrapKey)) {
		t.Fatal("wrap key differs after round trip")
	}
}

// wrapKeyBytes returns the serialized wrapping key k.
func wrapKeyBytes(t *testing.T, k hpke.PrivateKey) []byte {
	t.Helper()
	b, err := k.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// keyBlocks returns the PEM blocks of node.key in dir, in order.
func keyBlocks(t *testing.T, dir string) []*pem.Block {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "node.key"))
	if err != nil {
		t.Fatal(err)
	}
	var blocks []*pem.Block
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		blocks = append(blocks, block)
	}
	return blocks
}

// writeKeyBlocks replaces node.key in dir with blocks.
func writeKeyBlocks(t *testing.T, dir string, blocks []*pem.Block) {
	t.Helper()
	var data []byte
	for _, block := range blocks {
		data = append(data, pem.EncodeToMemory(block)...)
	}
	if err := os.WriteFile(filepath.Join(dir, "node.key"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestNodeKeyHoldsWrapKeyInItsOwnBlock(t *testing.T) {
	dir, id := savedIdentity(t)
	blocks := keyBlocks(t, dir)
	if len(blocks) != 2 || blocks[0].Type != "PRIVATE KEY" || blocks[1].Type != "HOMESTEAD MLKEM768-X25519 PRIVATE KEY" {
		t.Fatalf("node.key holds %d blocks %v, want a PRIVATE KEY block and then a HOMESTEAD MLKEM768-X25519 PRIVATE KEY block", len(blocks), blockTypes(blocks))
	}
	if !bytes.Equal(blocks[1].Bytes, wrapKeyBytes(t, id.WrapKey)) {
		t.Fatal("the wrapping key block does not hold the key's Bytes()")
	}
}

func blockTypes(blocks []*pem.Block) []string {
	types := make([]string, len(blocks))
	for i, block := range blocks {
		types[i] = block.Type
	}
	return types
}

func TestCheckWrapKEM(t *testing.T) {
	if id := WrapKEM().ID(); id != hpke.MLKEM768X25519().ID() {
		t.Fatalf("WrapKEM is HPKE KEM 0x%04x, want MLKEM768-X25519 (0x%04x)", id, hpke.MLKEM768X25519().ID())
	}
	if err := CheckWrapKEM(hpke.MLKEM768X25519()); err != nil {
		t.Fatalf("CheckWrapKEM(MLKEM768-X25519) = %v, want nil", err)
	}
	dhkem := hpke.DHKEM(ecdh.X25519())
	err := CheckWrapKEM(dhkem)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("0x%04x", dhkem.ID())) || !strings.Contains(err.Error(), "MLKEM768-X25519") {
		t.Fatalf("CheckWrapKEM(DHKEM(X25519)) = %v, want an error naming its KEM ID 0x%04x and MLKEM768-X25519", err, dhkem.ID())
	}
}

func TestSaveIdentityRefusesWrapKeyOfAnotherKEM(t *testing.T) {
	dir := t.TempDir()
	id, err := NewIdentity("kitchen")
	if err != nil {
		t.Fatal(err)
	}
	dhkem := hpke.DHKEM(ecdh.X25519())
	if id.WrapKey, err = dhkem.GenerateKey(); err != nil {
		t.Fatal(err)
	}

	err = SaveIdentity(dir, id)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("0x%04x", dhkem.ID())) {
		t.Fatalf("SaveIdentity = %v, want an error naming the wrapping key's KEM, 0x%04x", err, dhkem.ID())
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("dir entries after the refused save = %v, %v; want none", entries, err)
	}
}

func TestLoadIdentityRejectsCorruptWrapKey(t *testing.T) {
	dir, _ := savedIdentity(t)
	blocks := keyBlocks(t, dir)
	blocks[1].Bytes = blocks[1].Bytes[1:]
	writeKeyBlocks(t, dir, blocks)

	keyPath := filepath.Join(dir, "node.key")
	_, err := LoadIdentity(dir)
	if err == nil || !strings.Contains(err.Error(), keyPath) || !strings.Contains(err.Error(), "wrapping key") {
		t.Fatalf("err = %v, want an error naming %s and the wrapping key", err, keyPath)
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
	for _, tc := range []struct {
		block     int
		wrongType string
	}{
		{0, "EC PRIVATE KEY"},
		{0, "HOMESTEAD MLKEM768-X25519 PRIVATE KEY"},
		{1, "PUBLIC KEY"},
		{1, "PRIVATE KEY"}, // a PKCS#8 key, as the wrapping key once was
	} {
		dir, _ := savedIdentity(t)
		keyPath := filepath.Join(dir, "node.key")
		blocks := keyBlocks(t, dir)
		blocks[tc.block].Type = tc.wrongType
		writeKeyBlocks(t, dir, blocks)

		_, err := LoadIdentity(dir)
		if err == nil || !strings.Contains(err.Error(), keyPath) || !strings.Contains(err.Error(), strconv.Quote(tc.wrongType)) {
			t.Fatalf("block %d typed %q: err = %v, want an error naming %s and the type", tc.block, tc.wrongType, err, keyPath)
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

func TestConcurrentSaveIdentityHasOneWinner(t *testing.T) {
	dir := t.TempDir()
	const saves = 16
	ids := make([]*Identity, saves)
	for i := range ids {
		id, err := NewIdentity("kitchen")
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = id
	}

	errs := make([]error, saves)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			<-start
			errs[i] = SaveIdentity(dir, id)
		})
	}
	close(start)
	wg.Wait()

	var winners []int
	for i, err := range errs {
		if err == nil {
			winners = append(winners, i)
		}
	}
	if len(winners) != 1 {
		t.Fatalf("%d of %d concurrent saves succeeded (%v), want exactly one", len(winners), saves, winners)
	}
	got, err := LoadIdentity(dir)
	if want := ids[winners[0]]; err != nil || got.ID != want.ID || !got.CertKey.Equal(want.CertKey) {
		t.Fatalf("LoadIdentity = %v, %v; want the winning identity %v", got, err, want.ID)
	}
}

func TestCreateFileAtomicNeverReplaces(t *testing.T) {
	for name, plant := range map[string]func(t *testing.T, path string){
		"regular file": func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"dangling symbolic link": func(t *testing.T, path string) {
			if err := os.Symlink(filepath.Join(t.TempDir(), "target"), path); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "node.key")
			plant(t, path)
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}

			err = createFileAtomic(dir, nodeKeyFile, []byte("new"), 0o600)
			if !errors.Is(err, os.ErrExist) || !strings.Contains(err.Error(), path) {
				t.Fatalf("createFileAtomic = %v, want an os.ErrExist error naming %s", err, path)
			}
			after, err := os.Lstat(path)
			if err != nil || !os.SameFile(before, after) || after.ModTime() != before.ModTime() {
				t.Fatalf("%s changed: before %v, after %v, %v", path, before, after, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 {
				t.Fatalf("dir entries = %v, want only node.key", entries)
			}
		})
	}
}

// TestSaveIdentityAndLoadIdentityAgree checks every combination of the two
// identity files: LoadIdentity reports ErrNoIdentity exactly when SaveIdentity
// would save.
func TestSaveIdentityAndLoadIdentityAgree(t *testing.T) {
	for name, removed := range map[string][]string{
		"neither file":   {"node.json", "node.key"},
		"node.json only": {"node.key"},
		"node.key only":  {"node.json"},
		"both files":     nil,
	} {
		t.Run(name, func(t *testing.T) {
			dir, _ := savedIdentity(t)
			for _, f := range removed {
				if err := os.Remove(filepath.Join(dir, f)); err != nil {
					t.Fatal(err)
				}
			}
			_, loadErr := LoadIdentity(dir)
			next, err := NewIdentity("kitchen")
			if err != nil {
				t.Fatal(err)
			}
			saveErr := SaveIdentity(dir, next)
			if errors.Is(loadErr, ErrNoIdentity) != (saveErr == nil) {
				t.Fatalf("LoadIdentity = %v but SaveIdentity = %v; want ErrNoIdentity exactly when the save succeeds", loadErr, saveErr)
			}
		})
	}
}

func TestLoadIdentityReportsHalfSavedIdentity(t *testing.T) {
	dir, _ := savedIdentity(t)
	jsonPath, keyPath := filepath.Join(dir, "node.json"), filepath.Join(dir, "node.key")
	if err := os.Remove(jsonPath); err != nil { // as if a save stopped between the two files
		t.Fatal(err)
	}

	_, err := LoadIdentity(dir)
	if err == nil || errors.Is(err, ErrNoIdentity) || !strings.Contains(err.Error(), jsonPath) || !strings.Contains(err.Error(), keyPath) {
		t.Fatalf("LoadIdentity = %v, want a half-saved identity error naming %s and %s", err, keyPath, jsonPath)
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
	if bytes.Equal(wrapKeyBytes(t, a.WrapKey), wrapKeyBytes(t, b.WrapKey)) {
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
