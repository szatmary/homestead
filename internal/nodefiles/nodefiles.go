// Package nodefiles owns everything a node keeps on disk besides the store:
// its identity and private keys, its certificates, and a cached member list.
package nodefiles

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/google/uuid"
	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// dataFile is the name of a file the node keeps in its data directory.
type dataFile string

const (
	nodeJSONFile dataFile = "node.json"
	nodeKeyFile  dataFile = "node.key"
	nodeCertFile dataFile = "node.crt"
	caCertFile   dataFile = "ca.crt"
	membersFile  dataFile = "members.json"
	storeFile    dataFile = "store.db"
	socketFile   dataFile = "homestead.sock"
)

// in returns the path of f inside the data directory dir.
func (f dataFile) in(dir string) string { return filepath.Join(dir, string(f)) }

const (
	// pemTypePrivate is the PEM block type of a PKCS#8 private key.
	pemTypePrivate = "PRIVATE KEY"
	// pemTypeWrapKey is the PEM block type of the wrapping key, which holds
	// the key's hpke.PrivateKey.Bytes(). PKCS#8 has no encoding for it.
	pemTypeWrapKey   = "HOMESTEAD MLKEM768-X25519 PRIVATE KEY"
	keyFileMode      = 0o600
	publicFileMode   = 0o644
	insecureModeMask = 0o077
)

// WrapKEM returns the KEM of every node's wrapping key, and so of every wrap
// of the cluster data key: hybrid ML-KEM-768 with X25519 (X-Wing), so that a
// wrap recorded today cannot be opened by a quantum computer later (spec §4).
// It is the one definition: node.key, the wraps, and the wrapping public key
// in a node record all use it.
func WrapKEM() hpke.KEM { return hpke.MLKEM768X25519() }

// CheckWrapKEM returns nil if kem is WrapKEM, and otherwise an error naming
// kem's ID and WrapKEM's, which the caller prefixes with whose key it is.
func CheckWrapKEM(kem hpke.KEM) error {
	if want := WrapKEM(); kem.ID() != want.ID() {
		return fmt.Errorf("its HPKE KEM is 0x%04x, want MLKEM768-X25519 (0x%04x)", kem.ID(), want.ID())
	}
	return nil
}

// Identity is a node's permanent identity: its ID, name, and both private keys.
type Identity struct {
	ID      uuid.UUID
	Name    string
	CertKey *ecdsa.PrivateKey // P-256, signs the node certificate
	WrapKey hpke.PrivateKey   // MLKEM768-X25519, unwraps the cluster data key
}

// Local is the per-node configuration stored in node.json. It holds no secrets.
type Local struct {
	ID       uuid.UUID   `json:"id"`
	Name     string      `json:"name"`
	Priority pb.Priority `json:"priority"`
}

// Member is one entry of the cached member list.
type Member struct {
	ID            uuid.UUID `json:"id"`
	CertPublicKey []byte    `json:"cert_public_key"`
	Approved      bool      `json:"approved"`
	Addr          string    `json:"addr"`
}

// ErrInsecure reports a key file readable by someone other than its owner.
type ErrInsecure struct{ Path string }

func (e ErrInsecure) Error() string {
	return fmt.Sprintf("nodefiles: key file %s is readable by group or others; run chmod 600 on it", e.Path)
}

// ErrNoIdentity reports that the directory holds no node identity yet.
var ErrNoIdentity = errors.New("nodefiles: no identity")

// identityExists formats SaveIdentity's refusal from the directory and the
// identity file found in it.
const identityExists = "nodefiles: %s already holds a node identity (%s exists); wipe the cluster state before saving a new one"

// StorePath is the location of the store database inside dir.
func StorePath(dir string) string { return storeFile.in(dir) }

// SocketPath is the location of the control socket inside dir.
func SocketPath(dir string) string { return socketFile.in(dir) }

// NewIdentity generates a fresh identity with a new UUID and new keys.
func NewIdentity(name string) (*Identity, error) {
	certKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("nodefiles: generate certificate key: %w", err)
	}
	wrapKey, err := WrapKEM().GenerateKey()
	if err != nil {
		return nil, fmt.Errorf("nodefiles: generate wrapping key: %w", err)
	}
	return &Identity{ID: uuid.New(), Name: name, CertKey: certKey, WrapKey: wrapKey}, nil
}

// SaveIdentity writes node.key (both private keys, mode 0600) and then
// node.json (ID and name, priority unset). It refuses to replace an identity
// in dir, whole or half-saved: it fails if either file exists, and a node that
// needs a new identity calls WipeCluster first.
//
// node.key is created with a hard link, which fails if the file exists, so
// node.key is never replaced and of concurrent saves only one succeeds. A
// crash after node.key and before node.json leaves a half-saved identity,
// which LoadIdentity reports.
func SaveIdentity(dir string, id *Identity) error {
	// Checked first so that node.json left over from an old identity, whose
	// node.key was removed, is not paired with a new node.key.
	_, err := os.Lstat(nodeJSONFile.in(dir))
	if err == nil {
		return fmt.Errorf(identityExists, dir, nodeJSONFile)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("nodefiles: check %s for an existing identity: %w", dir, err)
	}
	keyPEM, err := encodeKeys(id)
	if err != nil {
		return err
	}
	err = createFileAtomic(dir, nodeKeyFile, keyPEM, keyFileMode)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf(identityExists+": %w", dir, nodeKeyFile, err)
	}
	if err != nil {
		return err
	}
	return SaveLocal(dir, Local{ID: id.ID, Name: id.Name})
}

// LoadIdentity reads the identity saved by SaveIdentity. It returns
// ErrNoIdentity if neither node.json nor node.key exists, which is exactly
// when SaveIdentity would save. It returns an error naming both files if only
// one exists, ErrInsecure if node.key is readable by anyone other than its
// owner, and an error naming node.key if it is not a regular file (a symbolic
// link included).
func LoadIdentity(dir string) (*Identity, error) {
	local, err := LoadLocal(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, missingLocal(dir)
	}
	if err != nil {
		return nil, err
	}
	keyPath := nodeKeyFile.in(dir)
	keyPEM, err := readKeyFile(keyPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("nodefiles: %s exists but its key file %s is missing; wipe the cluster state and set the node up again: %w", nodeJSONFile.in(dir), keyPath, err)
	}
	if err != nil {
		return nil, err
	}
	certKey, wrapKey, err := decodeKeys(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("nodefiles: %s: %w", keyPath, err)
	}
	return &Identity{ID: local.ID, Name: local.Name, CertKey: certKey, WrapKey: wrapKey}, nil
}

// missingLocal explains a missing node.json: with no node.key either, dir holds
// no identity; with one, a save stopped between writing node.key and node.json.
func missingLocal(dir string) error {
	keyPath, jsonPath := nodeKeyFile.in(dir), nodeJSONFile.in(dir)
	_, err := os.Lstat(keyPath)
	if errors.Is(err, os.ErrNotExist) {
		return ErrNoIdentity
	}
	if err != nil {
		return fmt.Errorf("nodefiles: check %s for a half-saved identity: %w", dir, err)
	}
	return fmt.Errorf("nodefiles: %s exists but %s is missing: saving the node identity was interrupted; wipe the cluster state and set the node up again", keyPath, jsonPath)
}

// readKeyFile reads a private key file through a single handle, so the file
// checked is the file read. It is opened without following a symbolic link
// or waiting on a FIFO, and must be a regular file that only its owner can
// read.
func readKeyFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("nodefiles: key file %s is not a regular file: it is a symbolic link", path)
	}
	if err != nil {
		return nil, fmt.Errorf("nodefiles: open key file: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("nodefiles: key file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("nodefiles: key file %s is not a regular file: its mode is %s", path, info.Mode())
	}
	if info.Mode().Perm()&insecureModeMask != 0 {
		return nil, ErrInsecure{Path: path}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("nodefiles: read key file: %w", err)
	}
	return data, nil
}

// SaveLocal writes node.json.
func SaveLocal(dir string, l Local) error {
	return saveJSON(dir, nodeJSONFile, l)
}

// LoadLocal reads node.json. A missing file satisfies errors.Is(err, os.ErrNotExist).
func LoadLocal(dir string) (Local, error) {
	var l Local
	err := loadJSON(dir, nodeJSONFile, &l)
	return l, err
}

// SaveCerts writes the node certificate and the CA certificate.
func SaveCerts(dir string, nodeCertPEM, caCertPEM []byte) error {
	if err := writeFileAtomic(dir, nodeCertFile, nodeCertPEM, publicFileMode); err != nil {
		return err
	}
	return writeFileAtomic(dir, caCertFile, caCertPEM, publicFileMode)
}

// LoadCerts reads the node certificate and the CA certificate.
func LoadCerts(dir string) (nodeCertPEM, caCertPEM []byte, err error) {
	nodeCertPEM, err = os.ReadFile(nodeCertFile.in(dir))
	if err != nil {
		return nil, nil, fmt.Errorf("nodefiles: read node certificate: %w", err)
	}
	caCertPEM, err = os.ReadFile(caCertFile.in(dir))
	if err != nil {
		return nil, nil, fmt.Errorf("nodefiles: read CA certificate: %w", err)
	}
	return nodeCertPEM, caCertPEM, nil
}

// SaveMembers writes the cached member list.
func SaveMembers(dir string, m []Member) error {
	return saveJSON(dir, membersFile, m)
}

// LoadMembers reads the cached member list.
func LoadMembers(dir string) ([]Member, error) {
	var m []Member
	if err := loadJSON(dir, membersFile, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// WipeCluster removes the node's cluster state: identity, certificates,
// member list, and store. The directory and the control socket stay.
func WipeCluster(dir string) error {
	for _, f := range []dataFile{nodeJSONFile, nodeKeyFile, nodeCertFile, caCertFile, membersFile, storeFile} {
		if err := os.Remove(f.in(dir)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("nodefiles: wipe: %w", err)
		}
	}
	return nil
}

// encodeKeys returns node.key's contents: the certificate key as a PKCS#8
// block, then the wrapping key in a block of its own type. A wrapping key of
// any KEM but WrapKEM is an error, naming its KEM: the block type names the
// KEM, and decodeKeys reads the key as one of it.
func encodeKeys(id *Identity) ([]byte, error) {
	certDER, err := x509.MarshalPKCS8PrivateKey(id.CertKey)
	if err != nil {
		return nil, fmt.Errorf("nodefiles: encode certificate key: %w", err)
	}
	if err := CheckWrapKEM(id.WrapKey.KEM()); err != nil {
		return nil, fmt.Errorf("nodefiles: the wrapping key: %w", err)
	}
	wrapKey, err := id.WrapKey.Bytes()
	if err != nil {
		return nil, fmt.Errorf("nodefiles: encode wrapping key: %w", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: pemTypePrivate, Bytes: certDER})
	return append(certPEM, pem.EncodeToMemory(&pem.Block{Type: pemTypeWrapKey, Bytes: wrapKey})...), nil
}

// decodeKeys expects exactly two PEM blocks: the P-256 certificate key as
// PKCS#8, then the MLKEM768-X25519 wrapping key in a block of its own type.
func decodeKeys(data []byte) (*ecdsa.PrivateKey, hpke.PrivateKey, error) {
	certBlock, rest := pem.Decode(data)
	wrapBlock, rest := pem.Decode(rest)
	if certBlock == nil || wrapBlock == nil || len(rest) != 0 {
		return nil, nil, errors.New("expected exactly two PEM blocks, the certificate key and the wrapping key")
	}
	if certBlock.Type != pemTypePrivate {
		return nil, nil, fmt.Errorf("the certificate key's PEM block is %q, want %q", certBlock.Type, pemTypePrivate)
	}
	if wrapBlock.Type != pemTypeWrapKey {
		return nil, nil, fmt.Errorf("the wrapping key's PEM block is %q, want %q", wrapBlock.Type, pemTypeWrapKey)
	}
	certAny, err := x509.ParsePKCS8PrivateKey(certBlock.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parse certificate key: %w", err)
	}
	certKey, ok := certAny.(*ecdsa.PrivateKey)
	if !ok || certKey.Curve != elliptic.P256() {
		return nil, nil, errors.New("the certificate key is not an ECDSA P-256 key")
	}
	wrapKey, err := WrapKEM().NewPrivateKey(wrapBlock.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parse wrapping key: %w", err)
	}
	return certKey, wrapKey, nil
}

func saveJSON(dir string, f dataFile, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("nodefiles: encode %s: %w", f.in(dir), err)
	}
	return writeFileAtomic(dir, f, data, publicFileMode)
}

func loadJSON(dir string, f dataFile, v any) error {
	path := f.in(dir)
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("nodefiles: read %s: %w", path, err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("nodefiles: parse %s: %w", path, err)
	}
	return nil
}

// writeFileAtomic writes f via a temp file in dir, fsync, and rename, so a
// crash never leaves a half-written file under f. It replaces f if it exists.
func writeFileAtomic(dir string, f dataFile, data []byte, mode os.FileMode) error {
	tmp, err := writeTemp(dir, f, data, mode)
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, f.in(dir)); err != nil {
		return removeTemp(tmp, fmt.Errorf("nodefiles: write %s: %w", f.in(dir), err))
	}
	return syncDir(dir)
}

// createFileAtomic is writeFileAtomic for a file that must not exist yet. It
// installs the temp file with a hard link, which fails if anything, even a
// dangling symbolic link, already has f's name, so f is never replaced. If f
// exists the error satisfies errors.Is(err, os.ErrExist).
func createFileAtomic(dir string, f dataFile, data []byte, mode os.FileMode) error {
	tmp, err := writeTemp(dir, f, data, mode)
	if err != nil {
		return err
	}
	path := f.in(dir)
	if err := os.Link(tmp, path); err != nil {
		return removeTemp(tmp, fmt.Errorf("nodefiles: create %s: %w", path, err))
	}
	if err := os.Remove(tmp); err != nil {
		return fmt.Errorf("nodefiles: created %s, but its temp file %s, a second name for it, was left behind: %w", path, tmp, err)
	}
	return syncDir(dir)
}

// writeTemp writes data with mode to a new temp file in dir named after f,
// syncs it, and returns its path.
func writeTemp(dir string, f dataFile, data []byte, mode os.FileMode) (string, error) {
	tmp, err := os.CreateTemp(dir, string(f)+".tmp-*")
	if err != nil {
		return "", fmt.Errorf("nodefiles: write %s: %w", f.in(dir), err)
	}
	if err := writeAndSync(tmp, data, mode); err != nil {
		return "", removeTemp(tmp.Name(), fmt.Errorf("nodefiles: write %s: %w", f.in(dir), err))
	}
	return tmp.Name(), nil
}

// removeTemp deletes the temp file of a write that failed with err. A failed
// removal is joined into err: the file left behind may hold a private key.
func removeTemp(path string, err error) error {
	if rmErr := os.Remove(path); rmErr != nil {
		return errors.Join(err, fmt.Errorf("nodefiles: temp file %s was left behind: %w", path, rmErr))
	}
	return err
}

func writeAndSync(f *os.File, data []byte, mode os.FileMode) error {
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("nodefiles: sync %s: %w", dir, err)
	}
	if err := d.Sync(); err != nil {
		d.Close()
		return fmt.Errorf("nodefiles: sync %s: %w", dir, err)
	}
	return d.Close()
}
