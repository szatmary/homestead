// Package nodefiles owns everything a node keeps on disk besides the store:
// its identity and private keys, its certificates, and a cached member list.
package nodefiles

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

const (
	nodeJSONFile     = "node.json"
	nodeKeyFile      = "node.key"
	nodeCertFile     = "node.crt"
	caCertFile       = "ca.crt"
	membersFile      = "members.json"
	storeFile        = "store.db"
	socketFile       = "homestead.sock"
	pemTypePrivate   = "PRIVATE KEY"
	keyFileMode      = 0o600
	publicFileMode   = 0o644
	insecureModeMask = 0o077
)

// Identity is a node's permanent identity: its ID, name, and both private keys.
type Identity struct {
	ID      uuid.UUID
	Name    string
	CertKey *ecdsa.PrivateKey // P-256, signs the node certificate
	WrapKey *ecdh.PrivateKey  // X25519, unwraps the cluster data key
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

// StorePath is the location of the store database inside dir.
func StorePath(dir string) string { return filepath.Join(dir, storeFile) }

// SocketPath is the location of the control socket inside dir.
func SocketPath(dir string) string { return filepath.Join(dir, socketFile) }

// NewIdentity generates a fresh identity with a new UUID and new keys.
func NewIdentity(name string) (*Identity, error) {
	certKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("nodefiles: generate certificate key: %w", err)
	}
	wrapKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("nodefiles: generate wrapping key: %w", err)
	}
	return &Identity{ID: uuid.New(), Name: name, CertKey: certKey, WrapKey: wrapKey}, nil
}

// SaveIdentity writes node.json (ID and name, priority unset) and node.key
// (both private keys, mode 0600).
func SaveIdentity(dir string, id *Identity) error {
	keyPEM, err := encodeKeys(id)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(dir, nodeKeyFile, keyPEM, keyFileMode); err != nil {
		return err
	}
	return SaveLocal(dir, Local{ID: id.ID, Name: id.Name})
}

// LoadIdentity reads the identity saved by SaveIdentity. It returns
// ErrNoIdentity if the directory has none, and ErrInsecure if node.key is
// readable by anyone other than its owner.
func LoadIdentity(dir string) (*Identity, error) {
	local, err := LoadLocal(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoIdentity
	}
	if err != nil {
		return nil, err
	}
	keyPath := filepath.Join(dir, nodeKeyFile)
	info, err := os.Stat(keyPath)
	if err != nil {
		return nil, fmt.Errorf("nodefiles: %s exists but its key file is unreadable: %w", filepath.Join(dir, nodeJSONFile), err)
	}
	if info.Mode().Perm()&insecureModeMask != 0 {
		return nil, ErrInsecure{Path: keyPath}
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("nodefiles: read %s: %w", keyPath, err)
	}
	certKey, wrapKey, err := decodeKeys(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("nodefiles: %s: %w", keyPath, err)
	}
	return &Identity{ID: local.ID, Name: local.Name, CertKey: certKey, WrapKey: wrapKey}, nil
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
	nodeCertPEM, err = os.ReadFile(filepath.Join(dir, nodeCertFile))
	if err != nil {
		return nil, nil, fmt.Errorf("nodefiles: read node certificate: %w", err)
	}
	caCertPEM, err = os.ReadFile(filepath.Join(dir, caCertFile))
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
	for _, name := range []string{nodeJSONFile, nodeKeyFile, nodeCertFile, caCertFile, membersFile, storeFile} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("nodefiles: wipe: %w", err)
		}
	}
	return nil
}

func encodeKeys(id *Identity) ([]byte, error) {
	var out []byte
	for _, key := range []any{id.CertKey, id.WrapKey} {
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return nil, fmt.Errorf("nodefiles: encode private key: %w", err)
		}
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: pemTypePrivate, Bytes: der})...)
	}
	return out, nil
}

// decodeKeys expects exactly two PKCS#8 blocks: the P-256 certificate key,
// then the X25519 wrapping key.
func decodeKeys(data []byte) (*ecdsa.PrivateKey, *ecdh.PrivateKey, error) {
	certBlock, rest := pem.Decode(data)
	wrapBlock, rest := pem.Decode(rest)
	if certBlock == nil || wrapBlock == nil || len(rest) != 0 {
		return nil, nil, errors.New("expected exactly two PEM private key blocks")
	}
	certAny, err := x509.ParsePKCS8PrivateKey(certBlock.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parse certificate key: %w", err)
	}
	certKey, ok := certAny.(*ecdsa.PrivateKey)
	if !ok || certKey.Curve != elliptic.P256() {
		return nil, nil, errors.New("first key is not an ECDSA P-256 key")
	}
	wrapAny, err := x509.ParsePKCS8PrivateKey(wrapBlock.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parse wrapping key: %w", err)
	}
	wrapKey, ok := wrapAny.(*ecdh.PrivateKey)
	if !ok || wrapKey.Curve() != ecdh.X25519() {
		return nil, nil, errors.New("second key is not an X25519 key")
	}
	return certKey, wrapKey, nil
}

func saveJSON(dir, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("nodefiles: encode %s: %w", name, err)
	}
	return writeFileAtomic(dir, name, data, publicFileMode)
}

func loadJSON(dir, name string, v any) error {
	path := filepath.Join(dir, name)
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("nodefiles: read %s: %w", path, err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("nodefiles: parse %s: %w", path, err)
	}
	return nil
}

// writeFileAtomic writes via a temp file in dir, fsync, and rename, so a
// crash never leaves a half-written file under name.
func writeFileAtomic(dir, name string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(dir, name+".tmp-*")
	if err != nil {
		return fmt.Errorf("nodefiles: write %s: %w", name, err)
	}
	tmpPath := tmp.Name()
	if err := writeAndSync(tmp, data, mode); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("nodefiles: write %s: %w", name, err)
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, name)); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("nodefiles: write %s: %w", name, err)
	}
	return syncDir(dir)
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
