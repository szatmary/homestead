package nodefiles

import (
	"bytes"
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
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
	if !got.WebKey.Equal(id.WebKey) {
		t.Fatal("web key differs after round trip")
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

// The PEM block types of node.key.
const (
	pkcs8Type   = "PRIVATE KEY"
	wrapKeyType = "HOMESTEAD MLKEM768-X25519 PRIVATE KEY"
)

func TestNodeKeyHoldsThreeKeysInPEMBlocks(t *testing.T) {
	dir, id := savedIdentity(t)
	blocks := keyBlocks(t, dir)
	if got, want := blockTypes(blocks), []string{pkcs8Type, pkcs8Type, wrapKeyType}; !slices.Equal(got, want) {
		t.Fatalf("node.key holds blocks %v, want %v", got, want)
	}
	for i, want := range []any{id.CertKey, id.WebKey} {
		key, err := x509.ParsePKCS8PrivateKey(blocks[i].Bytes)
		if err != nil {
			t.Fatal(err)
		}
		if !key.(interface{ Equal(crypto.PrivateKey) bool }).Equal(want) {
			t.Errorf("PKCS#8 block %d holds a %T that is not the identity's %T", i, key, want)
		}
	}
	if !bytes.Equal(blocks[2].Bytes, wrapKeyBytes(t, id.WrapKey)) {
		t.Fatal("the wrapping key block does not hold the key's Bytes()")
	}
}

func TestNewIdentityKeyKinds(t *testing.T) {
	id, err := NewIdentity("kitchen")
	if err != nil {
		t.Fatal(err)
	}
	if params := id.CertKey.PublicKey().Parameters(); params != mldsa.MLDSA65() {
		t.Errorf("certificate key is %v, want ML-DSA-65", params)
	}
	if id.WebKey.Curve != elliptic.P256() {
		t.Errorf("web key is on %s, want P-256", id.WebKey.Curve.Params().Name)
	}
	if kem := id.WrapKey.KEM().ID(); kem != hpke.MLKEM768X25519().ID() {
		t.Errorf("wrapping key is of HPKE KEM 0x%04x, want MLKEM768-X25519", kem)
	}
}

func TestLoadIdentityTellsTheKeysApartByType(t *testing.T) {
	dir, id := savedIdentity(t)
	blocks := keyBlocks(t, dir)
	slices.Reverse(blocks) // the wrapping key, the web key, then the certificate key
	writeKeyBlocks(t, dir, blocks)

	got, err := LoadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !got.CertKey.Equal(id.CertKey) || !got.WebKey.Equal(id.WebKey) || !bytes.Equal(wrapKeyBytes(t, got.WrapKey), wrapKeyBytes(t, id.WrapKey)) {
		t.Fatal("the keys differ after reading node.key with its blocks in another order")
	}
}

// pkcs8Block returns a PEM block holding key as PKCS#8.
func pkcs8Block(t *testing.T, key any) *pem.Block {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return &pem.Block{Type: pkcs8Type, Bytes: der}
}

func mustMLDSAKey(t *testing.T, params mldsa.Parameters) *mldsa.PrivateKey {
	t.Helper()
	key, err := mldsa.GenerateKey(params)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func mustECDSAKey(t *testing.T, curve elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestLoadIdentityRequiresOneKeyOfEachKind(t *testing.T) {
	_, ed25519Key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		block    int // the PKCS#8 block replaced: 0 the certificate key, 1 the web key
		key      any
		mentions string
	}{
		{"two ML-DSA keys", 1, mustMLDSAKey(t, mldsa.MLDSA65()), "two ML-DSA"},
		{"two ECDSA keys", 0, mustECDSAKey(t, elliptic.P256()), "two ECDSA"},
		{"ML-DSA-44 certificate key", 0, mustMLDSAKey(t, mldsa.MLDSA44()), "ML-DSA-44"},
		{"ML-DSA-87 certificate key", 0, mustMLDSAKey(t, mldsa.MLDSA87()), "ML-DSA-87"},
		{"P-384 web key", 1, mustECDSAKey(t, elliptic.P384()), "P-384"},
		{"Ed25519 key", 1, ed25519Key, "ed25519"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _ := savedIdentity(t)
			keyPath := filepath.Join(dir, "node.key")
			blocks := keyBlocks(t, dir)
			blocks[tc.block] = pkcs8Block(t, tc.key)
			writeKeyBlocks(t, dir, blocks)

			_, err := LoadIdentity(dir)
			if err == nil || !strings.Contains(err.Error(), keyPath) || !strings.Contains(err.Error(), tc.mentions) {
				t.Fatalf("err = %v, want an error naming %s and %q", err, keyPath, tc.mentions)
			}
		})
	}
}

func TestSaveIdentityRefusesKeysOfAnotherKind(t *testing.T) {
	for name, tc := range map[string]struct {
		change   func(t *testing.T, id *Identity)
		mentions string
	}{
		"ML-DSA-44 certificate key": {func(t *testing.T, id *Identity) { id.CertKey = mustMLDSAKey(t, mldsa.MLDSA44()) }, "ML-DSA-44"},
		"P-384 web key":             {func(t *testing.T, id *Identity) { id.WebKey = mustECDSAKey(t, elliptic.P384()) }, "P-384"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			id, err := NewIdentity("kitchen")
			if err != nil {
				t.Fatal(err)
			}
			tc.change(t, id)
			if err := SaveIdentity(dir, id); err == nil || !strings.Contains(err.Error(), tc.mentions) {
				t.Fatalf("SaveIdentity = %v, want an error naming %q", err, tc.mentions)
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Fatalf("dir entries after the refused save = %v, %v; want none", entries, err)
			}
		})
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
	blocks[2].Bytes = blocks[2].Bytes[1:]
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
		var insecure insecureError
		if !errors.As(err, &insecure) {
			t.Fatalf("mode %o: err = %v, want insecureError", mode, err)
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
	if err == nil || errors.Is(err, ErrNoIdentity) || !errors.Is(err, os.ErrNotExist) || !strings.HasSuffix(err.Error(), StartAfresh(dir)) {
		t.Fatalf("err = %v, want a specific missing-key error saying how to start afresh", err)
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
		{1, "PUBLIC KEY"},
		{0, wrapKeyType}, // two wrapping key blocks, and one PKCS#8 block
		{2, pkcs8Type},   // a PKCS#8 key, as the wrapping key once was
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

	if err := SaveIdentity(dir, second); err == nil || !strings.HasSuffix(err.Error(), StartAfresh(dir)) {
		t.Fatalf("second SaveIdentity: %v, want an error saying how to start afresh", err)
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

			err = createFileAtomic(dir, nodeKeyFile, []byte("new"))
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
	if err == nil || errors.Is(err, ErrNoIdentity) || !strings.Contains(err.Error(), jsonPath) || !strings.Contains(err.Error(), keyPath) || !strings.HasSuffix(err.Error(), StartAfresh(dir)) {
		t.Fatalf("LoadIdentity = %v, want a half-saved identity error naming %s and %s, and saying how to start afresh", err, keyPath, jsonPath)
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
	if a.WebKey.Equal(b.WebKey) {
		t.Fatal("identical web keys")
	}
	if bytes.Equal(wrapKeyBytes(t, a.WrapKey), wrapKeyBytes(t, b.WrapKey)) {
		t.Fatal("identical wrap keys")
	}
}

func TestLocalRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := Local{ID: uuid.New(), Name: "attic", Priority: pb.Priority_PRIORITY_PREFER}
	if err := saveLocal(dir, want); err != nil {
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

// SavePriority records the node's priority in node.json beside its identity,
// which it keeps; a directory with no identity is an error naming node.json.
func TestSavePriorityKeepsTheIdentity(t *testing.T) {
	dir, id := savedIdentity(t)
	if l, err := LoadLocal(dir); err != nil || l.Priority != pb.Priority_PRIORITY_UNSPECIFIED {
		t.Fatalf("a saved identity's node.json holds the priority %v (%v), want none", l.Priority, err)
	}
	for _, p := range []pb.Priority{pb.Priority_PRIORITY_NEVER, pb.Priority_PRIORITY_PREFER} {
		if err := SavePriority(dir, p); err != nil {
			t.Fatal(err)
		}
		if l, err := LoadLocal(dir); err != nil || l != (Local{ID: id.ID, Name: id.Name, Priority: p}) {
			t.Fatalf("after SavePriority(%v), node.json holds %+v (%v)", p, l, err)
		}
	}
	if _, err := LoadIdentity(dir); err != nil {
		t.Fatalf("after SavePriority, LoadIdentity = %v", err)
	}

	empty := t.TempDir()
	if err := SavePriority(empty, pb.Priority_PRIORITY_NORMAL); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), LocalPath(empty)) {
		t.Fatalf("SavePriority with no identity = %v, want an error naming %s", err, LocalPath(empty))
	}
}

// someCerts are four distinct contents for the certificate files.
var someCerts = Certs{Node: []byte("node-pem"), Web: []byte("web-pem"), CA: []byte("ca-pem"), WebCA: []byte("web-ca-pem")}

func TestCertsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if err := SaveCerts(dir, someCerts); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{"node.crt": "node-pem", "web.crt": "web-pem", "ca.crt": "ca-pem", "web-ca.crt": "web-ca-pem"} {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil || string(data) != want {
			t.Errorf("%s holds %q, %v; want %q", file, data, err, want)
		}
	}
	got, err := LoadCerts(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Node, someCerts.Node) || !slices.Equal(got.Web, someCerts.Web) || !slices.Equal(got.CA, someCerts.CA) || !slices.Equal(got.WebCA, someCerts.WebCA) {
		t.Fatalf("LoadCerts = %q, want %q", got, someCerts)
	}
}

func TestLoadCertsNamesAMissingFile(t *testing.T) {
	for _, file := range []string{"node.crt", "web.crt", "ca.crt", "web-ca.crt"} {
		dir := t.TempDir()
		if err := SaveCerts(dir, someCerts); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, file)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadCerts(dir); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), path) {
			t.Errorf("LoadCerts without %s = %v, want a not-exist error naming %s", file, err, path)
		}
	}
}

func TestMembersRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := []Member{
		{ID: uuid.New(), CertPublicKey: []byte{1, 2, 3}, State: pb.NodeState_NODE_STATE_APPROVED, Priority: pb.Priority_PRIORITY_NEVER},
		{ID: uuid.New(), CertPublicKey: []byte{4, 5}, State: pb.NodeState_NODE_STATE_REMOVED, Priority: pb.Priority_PRIORITY_PREFER},
		{ID: uuid.New(), CertPublicKey: []byte{6}, State: pb.NodeState_NODE_STATE_APPROVED, Priority: pb.Priority_PRIORITY_AVOID},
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
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("members = %+v, want %+v", got, want)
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
	if got := MembersPath("/d"); got != "/d/members.json" {
		t.Fatalf("MembersPath = %q", got)
	}
	if got := LocalPath("/d"); got != "/d/node.json" {
		t.Fatalf("LocalPath = %q", got)
	}
	if got := SocketPath("/d"); got != "/d/homestead.sock" {
		t.Fatalf("SocketPath = %q", got)
	}
}

func TestWipeClusterRemovesEverything(t *testing.T) {
	dir, _ := savedIdentity(t)
	if err := SaveCerts(dir, someCerts); err != nil {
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

// IdentityAlone holds for both identity files and no other cluster file,
// whatever else the directory holds, and for nothing less or more.
func TestIdentityAlone(t *testing.T) {
	for _, tc := range []struct {
		name string
		// make changes the directory, which holds a saved identity.
		make func(t *testing.T, dir string)
		want bool
	}{
		{"empty", func(t *testing.T, dir string) { removeFile(t, LocalPath(dir)); removeFile(t, nodeKeyFile.in(dir)) }, false},
		{"identity", func(*testing.T, string) {}, true},
		{"identity and socket", func(t *testing.T, dir string) { writeFile(t, SocketPath(dir)) }, true},
		{"node.key alone", func(t *testing.T, dir string) { removeFile(t, LocalPath(dir)) }, false},
		{"node.json alone", func(t *testing.T, dir string) { removeFile(t, nodeKeyFile.in(dir)) }, false},
		{"identity and a certificate", func(t *testing.T, dir string) { writeFile(t, caCertFile.in(dir)) }, false},
		{"identity and members", func(t *testing.T, dir string) { writeFile(t, MembersPath(dir)) }, false},
		{"identity and store", func(t *testing.T, dir string) { writeFile(t, StorePath(dir)) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _ := savedIdentity(t)
			tc.make(t, dir)
			if got, err := IdentityAlone(dir); err != nil || got != tc.want {
				t.Fatalf("IdentityAlone = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func removeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

// A write that a crash cut short leaves its temp file, which may hold a
// private key, and a compaction of the store leaves its copy: a wipe removes
// those of the cluster files, and leaves any other file.
func TestWipeClusterRemovesLeftoverTempFiles(t *testing.T) {
	dir, _ := savedIdentity(t)
	for _, name := range []string{
		"node.key.tmp-123", "members.json.tmp-4", "store.db.tmp-5",
		"store.db.compact", // the copy a compaction of the store that a crash cut short leaves (store.Compact)
		"homestead.sock", "notes.txt", "node.key.old", "store.db.compact.old", "web.crt.compact",
	} {
		writeFile(t, filepath.Join(dir, name))
	}
	if err := WipeCluster(dir); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if want := []string{"homestead.sock", "node.key.old", "notes.txt", "store.db.compact.old", "web.crt.compact"}; !slices.Equal(left, want) {
		t.Fatalf("dir entries after wipe = %v, want %v", left, want)
	}
}

// StartAfresh names the directory, and everything a wipe deletes in it.
func TestStartAfreshNamesWhatAWipeDeletes(t *testing.T) {
	dir := t.TempDir()
	got := StartAfresh(dir)
	if !strings.Contains(got, dir) || !strings.Contains(got, ".tmp-") || !strings.Contains(got, "store.db.compact") {
		t.Fatalf("StartAfresh = %q, want it to name %s, the temp files, and the store's compaction copy", got, dir)
	}
	for _, f := range clusterFiles {
		if !strings.Contains(got, string(f)) {
			t.Errorf("StartAfresh = %q, want it to name %s", got, f)
		}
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

// PrepareDir makes a missing data directory the account's alone (spec §6), and
// keeps one that is already so as it is.
func TestPrepareDirMakesTheDirectory0700(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	for range 2 {
		if err := PrepareDir(dir); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("the data directory's mode is %v, want a directory of mode 0700", info.Mode())
		}
	}
}

// A data directory that group or others may list or write is refused, naming
// it: it holds the node's keys, and the local socket, whose access is the
// local commands' credential.
func TestPrepareDirRefusesAnOpenDirectory(t *testing.T) {
	for _, mode := range []os.FileMode{0o755, 0o750, 0o703, 0o730, 0o770, 0o707} {
		dir := filepath.Join(t.TempDir(), "data")
		if err := os.Mkdir(dir, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, mode); err != nil { // whatever the umask
			t.Fatal(err)
		}
		err := PrepareDir(dir)
		if err == nil || !strings.Contains(err.Error(), dir) || !strings.Contains(err.Error(), "chmod 700") {
			t.Fatalf("PrepareDir of a directory of mode %04o = %v, want an error naming it, and chmod 700", mode, err)
		}
	}
}

// A data directory that group and others may only search is kept as it is
// (spec §7.1): Podman 4.9 sets the account's home, which is the data
// directory, to 0711 when it starts a container in a user namespace.
func TestPrepareDirKeepsASearchableDirectory(t *testing.T) {
	for _, mode := range []os.FileMode{0o711, 0o701, 0o710} {
		dir := filepath.Join(t.TempDir(), "data")
		if err := os.Mkdir(dir, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, mode); err != nil { // whatever the umask
			t.Fatal(err)
		}
		if err := PrepareDir(dir); err != nil {
			t.Fatalf("PrepareDir of a directory of mode %04o = %v, want nil", mode, err)
		}
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Fatalf("the data directory's mode is %04o, want %04o kept", info.Mode().Perm(), mode)
		}
	}
}

// Every file the node writes in the data directory is its owner's alone
// (spec §7.1), certificates and member lists included: the directory itself
// may be searchable by others.
func TestEveryFileIsTheOwnersAlone(t *testing.T) {
	dir, id := savedIdentity(t)
	if err := SaveCerts(dir, someCerts); err != nil {
		t.Fatal(err)
	}
	if err := SaveMembers(dir, nil); err != nil {
		t.Fatal(err)
	}
	if err := SavePeers(dir, []Peer{{ID: id.ID, Addr: "192.0.2.1:7443"}}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 8 { // node.json, node.key, four certificates, members.json, peers.json
		t.Fatalf("the data directory holds %d files, want 8", len(entries))
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %04o, want 0600", e.Name(), info.Mode().Perm())
		}
	}
}

// A data directory whose parent is missing is not made: the path is wrong.
func TestPrepareDirNeedsTheParent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing", "data")
	if err := PrepareDir(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("PrepareDir of a directory whose parent is missing = %v, want os.ErrNotExist", err)
	}
}

func TestPeersRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if got, err := LoadPeers(dir); err != nil || got != nil {
		t.Fatalf("LoadPeers with no peers.json = %v, %v; want no peers", got, err)
	}
	want := []Peer{{ID: uuid.New(), Addr: "10.0.0.2:7443"}, {ID: uuid.New(), Addr: "kitchen.local:7443"}}
	if err := SavePeers(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := LoadPeers(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LoadPeers = %v, want %v", got, want)
	}
	if err := WipeCluster(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(PeersPath(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("peers.json after WipeCluster: %v, want it gone", err)
	}
}

func TestStoragePaths(t *testing.T) {
	for _, tc := range []struct{ got, want string }{
		{StorageSocketPath("/d"), "/d/storage.sock"},
		{LocalDir("/d", "db"), "/d/local/db"},
		{LocalFolder("/d", "db", "/data/config"), "/d/local/db/data-config"},
		// A dash in the path is escaped, so the two can't collide.
		{LocalFolder("/d", "db", "/data-config"), `/d/local/db/data\x2dconfig`},
		{RunDir("/run/user/990"), "/run/user/990/homestead"},
		{MountPoint("/r", "db", "/data"), "/r/mounts/db/2f64617461"},
		{ShareMountPoint("/r", "7d0c35f4-1b1e-4a8e-9a43-6f6f3c1d2b5a"), "/r/shares/7d0c35f4-1b1e-4a8e-9a43-6f6f3c1d2b5a"},
	} {
		if tc.got != tc.want {
			t.Errorf("got %q, want %q", tc.got, tc.want)
		}
	}
}

// socketDir returns a new directory whose socket paths are short enough for
// a Unix socket: a test's own temporary directory may not be.
func socketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "hs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

func TestListenSocketRefusesALiveOne(t *testing.T) {
	path := StorageSocketPath(socketDir(t))
	ln, err := ListenSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	if second, err := ListenSocket(path); err == nil || !strings.Contains(err.Error(), "another homestead process serves "+path) {
		if second != nil {
			second.Close()
		}
		t.Fatalf("ListenSocket on a socket that a process serves = %v, want it refused, naming the socket", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the refused listen removed the live socket: %v", err)
	}
}

func TestListenSocketRemovesAStaleOne(t *testing.T) {
	path := StorageSocketPath(socketDir(t))
	left, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	left.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := left.Close(); err != nil {
		t.Fatal(err)
	}
	ln, err := ListenSocket(path)
	if err != nil {
		t.Fatalf("ListenSocket on a socket that a stopped process left = %v, want it replaced", err)
	}
	t.Cleanup(func() { ln.Close() })
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Type() != os.ModeSocket || info.Mode().Perm() != 0o600 {
		t.Fatalf("the socket is %v, want a socket of mode 0600", info.Mode())
	}
}

func TestListenSocketRefusesAFile(t *testing.T) {
	path := StorageSocketPath(socketDir(t))
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ListenSocket(path); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("ListenSocket where a file is = %v, want it refused, naming the file", err)
	}
}

// A socket whose folder is a file can't be listened on: the error names the
// path once.
func TestListenSocketUnderAFileNamesItOnce(t *testing.T) {
	file := filepath.Join(socketDir(t), "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	path := StorageSocketPath(file)
	if _, err := ListenSocket(path); err == nil || strings.Count(err.Error(), path) != 1 {
		t.Fatalf("ListenSocket under a file = %v, want an error naming %s once", err, path)
	}
}

// The folder of a container's secret files is the one systemd makes, in the
// account's runtime folder, for its RuntimeDirectory= line.
func TestSecretsDirs(t *testing.T) {
	const want = "/run/user/1000/homestead/secrets/app1"
	if got := SecretsDir(RunDir("/run/user/1000"), "app1"); got != want {
		t.Errorf("SecretsDir = %s, want %s", got, want)
	}
	if got := filepath.Join("/run/user/1000", SecretsRuntimeDirectory("app1")); got != want {
		t.Errorf("the runtime folder with SecretsRuntimeDirectory = %s, want %s", got, want)
	}
}
