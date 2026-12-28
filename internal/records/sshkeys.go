package records

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/store"
)

// maxSSHKeyRecordBytes is the most bytes an sshkey record's value may hold:
// an RSA key of 16384 bits, some 2.8 KiB, its name, and room to come.
const maxSSHKeyRecordBytes = 8 << 10

// SSHKey is a live sshkey record: a public key that may push and fetch every
// image recipe, under its ID (SSHKeyID).
type SSHKey struct {
	ID     string
	Public ssh.PublicKey
	Record *pb.SSHKeyRecord
}

// SSHKeyID is the store ID of the sshkey record of key: the hex SHA-256 of
// the key.
func SSHKeyID(key ssh.PublicKey) string {
	sum := sha256.Sum256(key.Marshal())
	return hex.EncodeToString(sum[:])
}

// SSHKeyKey is the store key of the sshkey record of id.
func SSHKeyKey(id string) store.Key { return store.Key{Kind: store.KindSSHKey, ID: id} }

// SSHKeyLine is key as an sshkey record holds it: its authorized_keys line,
// with no comment.
func SSHKeyLine(key ssh.PublicKey) string {
	return strings.TrimSuffix(string(ssh.MarshalAuthorizedKey(key)), "\n")
}

// SSHKeys returns every live sshkey record. A record that Check refuses is an
// error naming it.
func SSHKeys(s *store.Store) ([]SSHKey, error) {
	return checkedList(s, store.KindSSHKey, checkedSSHKey)
}

// HasSSHKey reports whether s holds a live sshkey record of key. A record
// that Check refuses is an error naming it.
func HasSSHKey(s *store.Store, key ssh.PublicKey) (bool, error) {
	_, ok, err := checkedGet(s, SSHKeyKey(SSHKeyID(key)), checkedSSHKey)
	return ok, err
}

// checkedSSHKey decodes r, a live sshkey record, and returns it if it passes
// Check.
func checkedSSHKey(r store.Record) (SSHKey, error) {
	if err := checkEncodedSize(r, maxSSHKeyRecordBytes); err != nil {
		return SSHKey{}, err
	}
	rec := &pb.SSHKeyRecord{}
	if err := proto.Unmarshal(r.Value, rec); err != nil {
		return SSHKey{}, fmt.Errorf("decode sshkey record %q: %w", r.Key.ID, err)
	}
	k, err := checkSSHKey(r.Key.ID, rec)
	if err != nil {
		return SSHKey{}, fmt.Errorf("records: sshkey record %q: %w", r.Key.ID, err)
	}
	return k, nil
}

// checkSSHKey applies Check's rules of sshkey records to rec, stored under
// id.
func checkSSHKey(id string, rec *pb.SSHKeyRecord) (SSHKey, error) {
	if err := CheckName(rec.GetName()); err != nil {
		return SSHKey{}, err
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(rec.GetPublicKey()))
	if err != nil {
		return SSHKey{}, fmt.Errorf("its public key: %w", err)
	}
	if rec.GetPublicKey() != SSHKeyLine(key) {
		return SSHKey{}, errors.New("its public key is more than the key's type and bytes")
	}
	if want := SSHKeyID(key); id != want {
		return SSHKey{}, fmt.Errorf("it is not stored under %q, the hex SHA-256 of its key", want)
	}
	if err := checkTime("created", rec.GetCreated()); err != nil {
		return SSHKey{}, err
	}
	return SSHKey{ID: id, Public: key, Record: rec}, nil
}
