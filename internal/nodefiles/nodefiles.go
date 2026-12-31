// Package nodefiles owns everything a node keeps on disk besides the store:
// its identity and private keys, its certificates, a cached member list, the
// last known address of each peer, and where its sockets and containers'
// folders go.
package nodefiles

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/coreos/go-systemd/v22/unit"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// dataFile is the name of a file the node keeps in its data directory.
type dataFile string

const (
	nodeJSONFile  dataFile = "node.json"
	nodeKeyFile   dataFile = "node.key"
	nodeCertFile  dataFile = "node.crt"
	webCertFile   dataFile = "web.crt"
	caCertFile    dataFile = "ca.crt"
	webCACertFile dataFile = "web-ca.crt"
	membersFile   dataFile = "members.json"
	peersFile     dataFile = "peers.json"
	storeFile     dataFile = "store.db"
	// storeCompactFile is the copy of the store that a compaction of it
	// makes beside it, and renames over it (store.Compact).
	storeCompactFile  dataFile = "store.db.compact"
	socketFile        dataFile = "homestead.sock"
	storageSocketFile dataFile = "storage.sock"
)

// The folders of containers' storage in the data directory: the Local folders
// the node keeps for containers, its copies of their Cluster folders and
// those folders' logs. In the run directory (RunDir): the mount points of the
// storage-client, of containers' Local and Cluster folders, and of shares; and
// containers' secret files.
const (
	localDir          = "local"
	clusterFoldersDir = "synced"
	clusterLogDir     = "synced-log"
	runDir            = "homestead"
	mountsDir         = "mounts"
	sharesDir         = "shares"
	secretsDir        = "secrets"
)

// in returns the path of f inside the data directory dir.
func (f dataFile) in(dir string) string { return filepath.Join(dir, string(f)) }

// tempPrefix begins the name of every temp file that a write of f makes
// (writeTemp).
func (f dataFile) tempPrefix() string { return string(f) + ".tmp-" }

const (
	// pemTypePrivate is the PEM block type of a PKCS#8 private key.
	pemTypePrivate = "PRIVATE KEY"
	// pemTypeWrapKey is the PEM block type of the wrapping key, which holds
	// the key's hpke.PrivateKey.Bytes(). PKCS#8 has no encoding for it.
	pemTypeWrapKey   = "HOMESTEAD MLKEM768-X25519 PRIVATE KEY"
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

// Identity is a node's permanent identity: its ID, name, and its three private
// keys. Each key is of the one kind given here; SaveIdentity and LoadIdentity
// refuse any other.
type Identity struct {
	ID   uuid.UUID
	Name string
	// CertKey is the ML-DSA-65 key of the node certificate, with which the
	// node proves itself to other nodes and to every client that can verify
	// ML-DSA.
	CertKey *mldsa.PrivateKey
	// WebKey is the ECDSA P-256 key of the web certificate, which the node
	// shows browsers, since they cannot verify ML-DSA.
	WebKey *ecdsa.PrivateKey
	// WrapKey is the MLKEM768-X25519 key that unwraps the cluster data key.
	WrapKey hpke.PrivateKey
}

// Local is the per-node configuration stored in node.json. It holds no
// secrets. Priority is a cached copy of this node's own priority, as its
// approved node record holds it, so that the node knows its rank, and so
// whether it holds a store, before it reaches anyone (spec §6); it is
// unspecified until the node is a member (SavePriority). DataLevel is the
// cluster's data level as this node last knew it (records.ClusterLevel), so
// that a worker, which holds no store, follows no member of an older release
// as it starts (SaveDataLevel).
type Local struct {
	ID        uuid.UUID   `json:"id"`
	Name      string      `json:"name"`
	Priority  pb.Priority `json:"priority"`
	DataLevel uint32      `json:"data_level,omitempty"`
}

// Member is one entry of the cached member list, members.json: what a node
// that holds no store, a worker, needs of one member for its member view,
// its peer checks, and its status. Name is the member's display name.
// CertPublicKey is the PKIX DER of the member's ML-DSA-65 certificate key,
// and Name, State and Priority are as its node record holds them: a REMOVED
// member stays in the list, so the node can tell it so, with no name and no
// priority once removal has trimmed its record (spec §5.5).
type Member struct {
	ID            uuid.UUID    `json:"id"`
	Name          string       `json:"name"`
	CertPublicKey []byte       `json:"cert_public_key"`
	State         pb.NodeState `json:"state"`
	Priority      pb.Priority  `json:"priority"`
}

// Peer is one entry of peers.json: the last address, host:port, at which a
// member knew a peer.
type Peer struct {
	ID   uuid.UUID `json:"id"`
	Addr string    `json:"addr"`
}

// insecureError reports a key file readable by someone other than its owner.
type insecureError struct{ Path string }

func (e insecureError) Error() string {
	return fmt.Sprintf("nodefiles: key file %s is readable by group or others; run chmod 600 on it", e.Path)
}

// ErrNoIdentity reports that the directory holds no node identity yet.
var ErrNoIdentity = errors.New("nodefiles: no identity")

// identityExists is SaveIdentity's refusal of dir, which holds an identity,
// as found reports.
func identityExists(dir string, found error) error {
	return fmt.Errorf("nodefiles: %s already holds a node identity (%w); %s", dir, found, StartAfresh(dir))
}

// StorePath is the location of the store database inside dir.
func StorePath(dir string) string { return storeFile.in(dir) }

// StoreCompactPath is the path, in dir, of the copy of the store that a
// compaction of it makes beside it, and renames over it (store.Compact).
// Only a compaction makes a file there, so a compaction may remove one that a
// crash left, and so may a wipe (WipeCluster).
func StoreCompactPath(dir string) string { return storeCompactFile.in(dir) }

// MembersPath is the path of the cached member list, members.json, in dir.
func MembersPath(dir string) string { return membersFile.in(dir) }

// PeersPath is the path of peers.json, the last known address of each peer,
// in dir.
func PeersPath(dir string) string { return peersFile.in(dir) }

// LocalPath is the path of node.json, which holds Local, in dir.
func LocalPath(dir string) string { return nodeJSONFile.in(dir) }

// NodeCertPath is the path of node.crt, the node certificate, in dir.
func NodeCertPath(dir string) string { return nodeCertFile.in(dir) }

// CACertPath is the path of ca.crt, the cluster CA certificate, in dir.
func CACertPath(dir string) string { return caCertFile.in(dir) }

// SocketPath is the location of the control socket inside dir.
func SocketPath(dir string) string { return socketFile.in(dir) }

// StorageSocketPath is the location of the storage-client's socket inside
// dir, on which the daemon tells it what to mount.
func StorageSocketPath(dir string) string { return storageSocketFile.in(dir) }

// LocalDir is the folder, in dir, of the Local folders of container: one for
// each of its Local paths. Its name is the container's: the daemon marks it
// with the creation of the container it is of, so a container made again
// under the name takes the data an earlier one kept, and never data marked
// for deletion.
func LocalDir(dir, container string) string {
	return filepath.Join(dir, localDir, container)
}

// LocalFolder is the folder, in dir, that keeps path, a Local path in
// container. The path is escaped as systemd escapes a path into a unit name,
// which can be undone, and keeps /data-config and /data/config apart.
func LocalFolder(dir, container, path string) string {
	return filepath.Join(LocalDir(dir, container), unit.UnitNamePathEscape(path))
}

// ClusterFoldersDir is the folder, in dir, of this node's copies of the Cluster
// folders of container, marked with the creation of the container they are
// of, as LocalDir is.
func ClusterFoldersDir(dir, container string) string {
	return filepath.Join(dir, clusterFoldersDir, container)
}

// ClusterFolder is this node's copy, in dir, of path, a Cluster path in
// container, escaped as LocalFolder escapes a Local path.
func ClusterFolder(dir, container, path string) string {
	return filepath.Join(ClusterFoldersDir(dir, container), unit.UnitNamePathEscape(path))
}

// ClusterLogDir is the folder, in dir, of the logs of the Cluster folders of
// container: it goes with ClusterFoldersDir, and holds no mark of its own.
func ClusterLogDir(dir, container string) string {
	return filepath.Join(dir, clusterLogDir, container)
}

// ClusterLog is the folder, in dir, of the log of path, a Cluster path in
// container, and of how far this node's copy of it has come.
func ClusterLog(dir, container, path string) string {
	return filepath.Join(ClusterLogDir(dir, container), unit.UnitNamePathEscape(path))
}

// RunDir is Homestead's folder in runtime, the homestead account's runtime
// folder ($XDG_RUNTIME_DIR): the run directory, of the storage-client's mount
// points and of containers' secret files. The mount points aren't in the data
// directory: AppArmor's profile of fusermount3 (Ubuntu 26.04) refuses a mount
// under /var/lib, and allows one under /run/user/<uid>. A mount point lasts no
// longer than the machine runs.
func RunDir(runtime string) string { return filepath.Join(runtime, runDir) }

// MountsDir is the folder, in the run directory run, of the storage-client's
// mount points: a folder for each container, holding one for each path.
func MountsDir(run string) string { return filepath.Join(run, mountsDir) }

// MountPoint is where the storage-client, of the run directory run, mounts
// path, a Local or Cluster path in container: its name is the path's bytes in
// hex.
func MountPoint(run, container, path string) string {
	return filepath.Join(MountsDir(run), container, hex.EncodeToString([]byte(path)))
}

// SharesDir is the folder, in the run directory run, of the storage-client's
// mount points of shares: one for each share this node's containers use.
func SharesDir(run string) string { return filepath.Join(run, sharesDir) }

// ShareMountPoint is where the storage-client, of the run directory run,
// mounts the share whose ID is id, once for every container that uses it:
// each binds it.
func ShareMountPoint(run, id string) string { return filepath.Join(SharesDir(run), id) }

// SecretsDir is the folder, in the run directory run, of the secret files of
// container. It is in RAM, as the run directory is: SecretsDir(RunDir(rt), c)
// is rt joined with SecretsRuntimeDirectory(c), the folder systemd makes as
// the container's unit starts, and deletes as it stops, while the unit's
// definition names it then; the engine deletes it where it doesn't.
func SecretsDir(run, container string) string { return filepath.Join(run, secretsDir, container) }

// SecretsRuntimeDirectory is SecretsDir of container as a unit's
// RuntimeDirectory= names it: relative to the account's runtime folder,
// $XDG_RUNTIME_DIR.
func SecretsRuntimeDirectory(container string) string {
	return SecretsDir(runDir, container)
}

// NewIdentity generates a fresh identity with a new UUID and new keys.
func NewIdentity(name string) (*Identity, error) {
	certKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		return nil, fmt.Errorf("nodefiles: generate certificate key: %w", err)
	}
	webKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("nodefiles: generate web key: %w", err)
	}
	wrapKey, err := WrapKEM().GenerateKey()
	if err != nil {
		return nil, fmt.Errorf("nodefiles: generate wrapping key: %w", err)
	}
	return &Identity{ID: uuid.New(), Name: name, CertKey: certKey, WebKey: webKey, WrapKey: wrapKey}, nil
}

// PublicKeys are the public halves of an identity's three keys, encoded as
// its node record holds them.
type PublicKeys struct {
	Cert []byte // the certificate key, PKIX DER: the record's cert_public_key
	Wrap []byte // the wrapping key, hpke.PublicKey.Bytes(): its wrap_public_key
	Web  []byte // the web key, PKIX DER: its web_public_key
}

// PublicKeys returns the encodings of id's public keys.
func (id *Identity) PublicKeys() (PublicKeys, error) {
	cert, err := x509.MarshalPKIXPublicKey(id.CertKey.PublicKey())
	if err != nil {
		return PublicKeys{}, fmt.Errorf("nodefiles: encode the certificate public key of node %s: %w", id.ID, err)
	}
	web, err := x509.MarshalPKIXPublicKey(&id.WebKey.PublicKey)
	if err != nil {
		return PublicKeys{}, fmt.Errorf("nodefiles: encode the web public key of node %s: %w", id.ID, err)
	}
	return PublicKeys{Cert: cert, Wrap: id.WrapKey.PublicKey().Bytes(), Web: web}, nil
}

// checkKeys returns nil if each of id's keys is of the kind Identity gives,
// and otherwise an error naming the first that is not and its kind.
func checkKeys(id *Identity) error {
	if params := id.CertKey.PublicKey().Parameters(); params != mldsa.MLDSA65() {
		return fmt.Errorf("the certificate key is %v, want ML-DSA-65", params)
	}
	if id.WebKey.Curve != elliptic.P256() {
		return fmt.Errorf("the web key is ECDSA %s, want ECDSA P-256", id.WebKey.Curve.Params().Name)
	}
	if err := CheckWrapKEM(id.WrapKey.KEM()); err != nil {
		return fmt.Errorf("the wrapping key: %w", err)
	}
	return nil
}

// SaveIdentity writes node.key (the three private keys, mode 0600) and then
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
		return identityExists(dir, fmt.Errorf("%s exists", nodeJSONFile.in(dir)))
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("nodefiles: check %s for an existing identity: %w", dir, err)
	}
	keyPEM, err := encodeKeys(id)
	if err != nil {
		return err
	}
	err = createFileAtomic(dir, nodeKeyFile, keyPEM)
	if errors.Is(err, os.ErrExist) {
		return identityExists(dir, err)
	}
	if err != nil {
		return err
	}
	return saveLocal(dir, Local{ID: id.ID, Name: id.Name})
}

// LoadIdentity reads the identity saved by SaveIdentity. It returns
// ErrNoIdentity if neither node.json nor node.key exists, which is exactly
// when SaveIdentity would save. It returns an error naming both files if only
// one exists, and an error naming node.key if anyone other than its owner
// can read it or if it is not a regular file (a symbolic link included).
func LoadIdentity(dir string) (*Identity, error) {
	local, err := LoadLocal(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, missingLocal(dir)
	}
	if err != nil {
		return nil, err
	}
	keyPath := nodeKeyFile.in(dir)
	keyPEM, err := ReadKeyFile(keyPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("nodefiles: %s exists but its key file %s is missing: %w; %s", nodeJSONFile.in(dir), keyPath, err, StartAfresh(dir))
	}
	if err != nil {
		return nil, err
	}
	id, err := decodeKeys(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("nodefiles: %s: %w", keyPath, err)
	}
	id.ID, id.Name = local.ID, local.Name
	return id, nil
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
	return fmt.Errorf("nodefiles: %s exists but %s is missing: saving the node identity was interrupted; %s", keyPath, jsonPath, StartAfresh(dir))
}

// ReadKeyFile reads a private key file through a single handle, so the file
// checked is the file read. It is opened without following a symbolic link
// or waiting on a FIFO, and must be a regular file that only its owner can
// read.
func ReadKeyFile(path string) ([]byte, error) {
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
		return nil, insecureError{Path: path}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("nodefiles: read key file: %w", err)
	}
	return data, nil
}

// saveLocal writes node.json.
func saveLocal(dir string, l Local) error {
	return saveJSON(dir, nodeJSONFile, l)
}

// LoadLocal reads node.json. A missing file satisfies errors.Is(err,
// os.ErrNotExist).
func LoadLocal(dir string) (Local, error) {
	var l Local
	err := loadJSON(dir, nodeJSONFile, &l)
	return l, err
}

// SavePriority saves p, this node's own priority as its approved node record
// holds it, in node.json (Local.Priority), atomically, keeping the identity
// saved there, which must exist.
func SavePriority(dir string, p pb.Priority) error {
	return changeLocal(dir, func(l *Local) { l.Priority = p })
}

// SaveDataLevel saves level, the cluster's data level, in node.json
// (Local.DataLevel), as SavePriority saves a priority.
func SaveDataLevel(dir string, level uint32) error {
	return changeLocal(dir, func(l *Local) { l.DataLevel = level })
}

// changeLocal saves node.json, which must exist, as change leaves it,
// atomically. Two changes at once may lose one: the caller makes one at a
// time.
func changeLocal(dir string, change func(*Local)) error {
	l, err := LoadLocal(dir)
	if err != nil {
		return err
	}
	change(&l)
	return saveLocal(dir, l)
}

// Certs are a node's two certificates and the two CA certificates that issued
// them, each as PEM.
type Certs struct {
	Node  []byte // the ML-DSA-65 node certificate, in node.crt
	Web   []byte // the ECDSA P-256 web certificate, in web.crt
	CA    []byte // the cluster CA certificate, which issued Node, in ca.crt
	WebCA []byte // the web CA certificate, which issued Web, in web-ca.crt
}

// certFile is one of the certificates of a Certs and the file it is kept in.
type certFile struct {
	file dataFile
	pem  *[]byte
}

// files returns each of c's certificates with its file.
func (c *Certs) files() []certFile {
	return []certFile{{nodeCertFile, &c.Node}, {webCertFile, &c.Web}, {caCertFile, &c.CA}, {webCACertFile, &c.WebCA}}
}

// SaveCerts writes the four certificates, each to its own file. Each file is
// replaced atomically, but not the four together: a crash between them leaves
// some certificates old and some new.
func SaveCerts(dir string, c Certs) error {
	for _, f := range c.files() {
		if err := writeFileAtomic(dir, f.file, *f.pem); err != nil {
			return err
		}
	}
	return nil
}

// LoadCerts reads the four certificates. A missing file satisfies
// errors.Is(err, os.ErrNotExist), and the error names it.
func LoadCerts(dir string) (Certs, error) {
	var c Certs
	for _, f := range c.files() {
		data, err := os.ReadFile(f.file.in(dir))
		if err != nil {
			return Certs{}, fmt.Errorf("nodefiles: read certificate: %w", err)
		}
		*f.pem = data
	}
	return c, nil
}

// KeyPair returns the TLS certificate of certPEM, read from file, and key. As
// tls.X509KeyPair does, it refuses a certificate that does not carry key's
// public key, and the error names the file: certificates are saved one file
// at a time (SaveCerts), so a crash can leave one that belongs to another
// key.
func KeyPair(certPEM []byte, key crypto.Signer, file string) (*tls.Certificate, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("nodefiles: %s holds no PEM certificate", file)
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("nodefiles: parse the certificate in %s: %w", file, err)
	}
	pub, ok := leaf.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
	if !ok || !pub.Equal(key.Public()) {
		return nil, fmt.Errorf("nodefiles: the certificate in %s does not carry this node's key for it", file)
	}
	return &tls.Certificate{Certificate: [][]byte{block.Bytes}, PrivateKey: key, Leaf: leaf}, nil
}

// SaveMembers writes the cached member list, atomically.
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

// SavePeers writes peers.json, atomically.
func SavePeers(dir string, p []Peer) error {
	return saveJSON(dir, peersFile, p)
}

// LoadPeers reads peers.json. A member that has known no peer's address yet
// has saved none, so a missing file is no peers.
func LoadPeers(dir string) ([]Peer, error) {
	var p []Peer
	if err := loadJSON(dir, peersFile, &p); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return p, nil
}

// dirMode is the data directory's mode (spec §6): its owner's alone, the
// daemon's account. It holds the node's keys, and the local socket, whose
// access is the local commands' credential.
const dirMode = 0o700

// openDirMask is the bits of the data directory's mode that let group or
// others list it or write in it. Search alone is allowed (spec §7.1): Podman
// 4.9 sets the account's home, which is the data directory, to 0711 when it
// starts a container in a user namespace, and every file in it is 0600.
const openDirMask = 0o066

// OwnDirs returns the directories where the node whose data directory is
// dir keeps its own files, which no container may reach: dir, and
// DefaultDir, once if they are the same.
func OwnDirs(dir string) []string {
	if dir == DefaultDir() {
		return []string{dir}
	}
	return []string{dir, DefaultDir()}
}

// PrepareDir makes dir, the data directory, with mode 0700, if it does not
// exist; its parent must. A directory that group or others may list or
// write in is refused, naming it.
func PrepareDir(dir string) error {
	if err := os.Mkdir(dir, dirMode); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("nodefiles: make the data directory: %w", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("nodefiles: the data directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("nodefiles: the data directory %s is not a directory", dir)
	}
	if info.Mode().Perm()&openDirMask != 0 {
		return fmt.Errorf("nodefiles: the data directory %s is open to group or others (mode %04o): run chmod 700 on it", dir, info.Mode().Perm())
	}
	return nil
}

// socketMode is the mode of the local sockets in the data directory: their
// owner's alone, the daemon's account, which root reaches too. Reaching one
// is the credential of its calls.
const socketMode = 0o600

// ListenSocket listens on the Unix socket at path, mode 0600. A socket left
// there by a process that stopped without removing it is replaced; one that
// a process still serves, or a file that is not a socket, is an error naming
// it. Every error names path once: the errors of the calls on it name it
// already, and are wrapped without it.
func ListenSocket(path string) (net.Listener, error) {
	// The kernel's limit, with room for the terminating NUL.
	if limit := len(syscall.RawSockaddrUnix{}.Path) - 1; len(path) > limit {
		return nil, fmt.Errorf("nodefiles: the socket's path, %s, is %d bytes long, and a Unix socket's may be at most %d: choose a shorter data directory", path, len(path), limit)
	}
	if err := removeStaleSocket(path); err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("nodefiles: %w", err)
	}
	if err := os.Chmod(path, socketMode); err != nil {
		return nil, errors.Join(fmt.Errorf("nodefiles: the socket's mode: %w", err), ln.Close())
	}
	return ln, nil
}

// removeStaleSocket removes the socket at path if no process serves it: one
// left by a process that stopped without removing it. Nothing at path is no
// error.
func removeStaleSocket(path string) error {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("nodefiles: the socket: %w", err)
	case info.Mode().Type() != os.ModeSocket:
		return fmt.Errorf("nodefiles: %s, where a socket goes, is not a socket: move it away", path)
	}
	conn, err := net.Dial("unix", path)
	switch {
	case err == nil:
		return errors.Join(fmt.Errorf("nodefiles: another homestead process serves %s: stop it first", path), conn.Close())
	case !errors.Is(err, syscall.ECONNREFUSED):
		return fmt.Errorf("nodefiles: check whether another homestead process serves the socket: %w", err)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("nodefiles: remove the socket that a stopped process left: %w", err)
	}
	return nil
}

// clusterFiles are the node's cluster state: its identity, which
// SaveIdentity writes first, and then its certificates, member list, peer
// addresses, and store.
var clusterFiles = []dataFile{nodeJSONFile, nodeKeyFile, nodeCertFile, webCertFile, caCertFile, webCACertFile, membersFile, peersFile, storeFile}

// isIdentityFile reports whether f is one of the identity's files.
func isIdentityFile(f dataFile) bool { return f == nodeJSONFile || f == nodeKeyFile }

// WipeCluster removes the node's cluster state: identity, certificates,
// member list, peer addresses, and store; then the store's compaction copy,
// which a compaction that a crash cut short leaves beside the store
// (StoreCompactPath); and then any temp file of one of them, left by a
// write that a crash cut short, which may hold a private key (writeTemp).
// The directory, the control socket, and any other file stay.
func WipeCluster(dir string) error {
	for _, f := range clusterFiles {
		if err := removeIfThere(f.in(dir)); err != nil {
			return err
		}
	}
	if err := removeIfThere(StoreCompactPath(dir)); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("nodefiles: wipe: look for temp files left in %s: %w", dir, err)
	}
	for _, e := range entries {
		if isClusterTemp(e.Name()) {
			if err := removeIfThere(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// removeIfThere removes path, for WipeCluster, if it exists.
func removeIfThere(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("nodefiles: wipe: %w", err)
	}
	return nil
}

// isClusterTemp reports whether name is that of a temp file of one of the
// cluster files.
func isClusterTemp(name string) bool {
	return slices.ContainsFunc(clusterFiles, func(f dataFile) bool { return strings.HasPrefix(name, f.tempPrefix()) })
}

// StartAfresh says how to start the node whose data directory is dir
// afresh, in no cluster, by hand: delete what WipeCluster deletes. It ends
// the message of an error that stops the daemon starting, or the node
// being set up, over files that an init, a join, or a wipe that did not
// finish left in dir: no command can delete them then.
func StartAfresh(dir string) string {
	names := make([]string, len(clusterFiles))
	for i, f := range clusterFiles {
		names[i] = string(f)
	}
	return fmt.Sprintf("to start this node afresh, in no cluster, delete from %s each of %s and %s that is there, and any file whose name is one of those followed by .tmp- and more; then set the node up again with homestead init or homestead join", dir, strings.Join(names, ", "), storeCompactFile)
}

// IdentityAlone reports whether dir holds a node identity, both its files,
// and none of the node's other cluster files: what a join leaves until it is
// approved, and an init that stopped before it made its store (spec §6).
func IdentityAlone(dir string) (bool, error) {
	for _, f := range clusterFiles {
		_, err := os.Lstat(f.in(dir))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("nodefiles: check %s for the files of a node: %w", dir, err)
		}
		if exists := err == nil; exists != isIdentityFile(f) {
			return false, nil
		}
	}
	return true, nil
}

// encodeKeys returns node.key's contents: the certificate key and then the
// web key, each as a PKCS#8 block, and then the wrapping key in a block of its
// own type. A key of another kind than Identity gives is an error naming its
// kind: decodeKeys tells the two PKCS#8 keys apart by their kinds, and the
// wrapping key's block type names its KEM.
func encodeKeys(id *Identity) ([]byte, error) {
	if err := checkKeys(id); err != nil {
		return nil, fmt.Errorf("nodefiles: %w", err)
	}
	certDER, err := x509.MarshalPKCS8PrivateKey(id.CertKey)
	if err != nil {
		return nil, fmt.Errorf("nodefiles: encode certificate key: %w", err)
	}
	webDER, err := x509.MarshalPKCS8PrivateKey(id.WebKey)
	if err != nil {
		return nil, fmt.Errorf("nodefiles: encode web key: %w", err)
	}
	wrapKey, err := id.WrapKey.Bytes()
	if err != nil {
		return nil, fmt.Errorf("nodefiles: encode wrapping key: %w", err)
	}
	var out []byte
	for _, block := range []*pem.Block{
		{Type: pemTypePrivate, Bytes: certDER},
		{Type: pemTypePrivate, Bytes: webDER},
		{Type: pemTypeWrapKey, Bytes: wrapKey},
	} {
		out = append(out, pem.EncodeToMemory(block)...)
	}
	return out, nil
}

// decodeKeys returns an Identity holding the keys in node.key's contents, and
// no ID or name. It expects exactly three PEM blocks, in any order: two
// PKCS#8 blocks, the certificate key and the web key, told apart by the kind
// of key each holds, and the wrapping key in a block of its own type.
func decodeKeys(data []byte) (*Identity, error) {
	var pkcs8, wrap [][]byte
	for rest := data; len(rest) > 0; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			return nil, errors.New("it holds data that is not a PEM block")
		}
		switch block.Type {
		case pemTypePrivate:
			pkcs8 = append(pkcs8, block.Bytes)
		case pemTypeWrapKey:
			wrap = append(wrap, block.Bytes)
		default:
			return nil, fmt.Errorf("it holds a PEM block of type %q, want only %q and %q blocks", block.Type, pemTypePrivate, pemTypeWrapKey)
		}
	}
	if len(pkcs8) != 2 || len(wrap) != 1 {
		return nil, fmt.Errorf("it holds %d %q blocks and %d %q blocks, want 2, the certificate key and the web key, and 1, the wrapping key", len(pkcs8), pemTypePrivate, len(wrap), pemTypeWrapKey)
	}
	id := &Identity{}
	for _, der := range pkcs8 {
		if err := id.setPKCS8Key(der); err != nil {
			return nil, err
		}
	}
	wrapKey, err := WrapKEM().NewPrivateKey(wrap[0])
	if err != nil {
		return nil, fmt.Errorf("parse wrapping key: %w", err)
	}
	id.WrapKey = wrapKey
	if err := checkKeys(id); err != nil {
		return nil, err
	}
	return id, nil
}

// setPKCS8Key parses der, a PKCS#8 private key, and sets it as id's
// certificate key if it is an ML-DSA key, or as its web key if it is an ECDSA
// key. A key of any other kind, or a second key of either, is an error.
func (id *Identity) setPKCS8Key(der []byte) error {
	key, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return fmt.Errorf("parse a PKCS#8 key: %w", err)
	}
	switch key := key.(type) {
	case *mldsa.PrivateKey:
		if id.CertKey != nil {
			return errors.New("it holds two ML-DSA keys, want one, the certificate key, and one ECDSA key, the web key")
		}
		id.CertKey = key
	case *ecdsa.PrivateKey:
		if id.WebKey != nil {
			return errors.New("it holds two ECDSA keys, want one, the web key, and one ML-DSA key, the certificate key")
		}
		id.WebKey = key
	default:
		return fmt.Errorf("it holds a PKCS#8 key of type %T, want an ML-DSA certificate key and an ECDSA web key", key)
	}
	return nil
}

func saveJSON(dir string, f dataFile, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("nodefiles: encode %s: %w", f.in(dir), err)
	}
	return writeFileAtomic(dir, f, data)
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
func writeFileAtomic(dir string, f dataFile, data []byte) error {
	tmp, err := writeTemp(dir, f, data)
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
func createFileAtomic(dir string, f dataFile, data []byte) error {
	tmp, err := writeTemp(dir, f, data)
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

// writeTemp writes data to a new temp file in dir named after f, syncs it,
// and returns its path. os.CreateTemp makes the file 0600: every file in the
// data directory is its owner's alone, since others may search the directory
// (spec §7.1).
func writeTemp(dir string, f dataFile, data []byte) (string, error) {
	tmp, err := os.CreateTemp(dir, f.tempPrefix()+"*")
	if err != nil {
		return "", fmt.Errorf("nodefiles: write %s: %w", f.in(dir), err)
	}
	if err := writeAndSync(tmp, data); err != nil {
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

func writeAndSync(f *os.File, data []byte) error {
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
