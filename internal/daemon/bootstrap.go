package daemon

import (
	"crypto/ecdsa"
	"crypto/mldsa"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// bootstrapPriority is the first node's priority. The first node holds the
// only copy of the store and the CA keys, so it must be leader-eligible,
// whatever rank.DefaultPriority would give its machine.
const bootstrapPriority = pb.Priority_PRIORITY_NORMAL

// Bootstrap makes this uninitialized node the first member of a new cluster,
// as `homestead init` does (spec §8, §9). In order, it:
//  1. creates and saves the node's identity: its certificate, web, and
//     wrapping keys;
//  2. creates the cluster CA and the web CA;
//  3. creates the first data key, wraps it for this node, bound to the
//     cluster CA's fingerprint, and makes it current;
//  4. writes this node's APPROVED node record, with its three public keys;
//  5. stores both CA keys as secrets;
//  6. signs this node's node and web certificates, and saves them with both
//     CA certificates;
//  7. saves this node's priority in node.json;
//  8. seals the store, and compacts it (sealFoundingStore);
//  9. exempts this node from probation, for this process only.
//
// A node that has an identity, or a store, is refused: it belongs to a
// cluster already, or holds what is left of one.
func (c *Core) Bootstrap(name string) error {
	if c.id != nil {
		return fmt.Errorf("daemon: bootstrap: this node is already member %s of a cluster", c.id.ID)
	}
	storePath := nodefiles.StorePath(c.cfg.DataDir)
	switch _, err := os.Stat(storePath); {
	case err == nil:
		return fmt.Errorf("daemon: bootstrap: %s exists, left from an earlier cluster; %s", storePath, nodefiles.StartAfresh(c.cfg.DataDir))
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("daemon: bootstrap: check for a store left from an earlier cluster: %w", err)
	}
	id, err := nodefiles.NewIdentity(name)
	if err != nil {
		return err
	}
	if err := nodefiles.SaveIdentity(c.cfg.DataDir, id); err != nil {
		return err
	}
	now := c.cfg.Clock.Now()
	auth, err := newAuthorities(now)
	if err != nil {
		return err
	}
	fingerprint, err := ca.Fingerprint(auth.caPEM)
	if err != nil {
		return fmt.Errorf("daemon: bootstrap: %w", err)
	}
	s, err := store.Open(storePath)
	if err != nil {
		return fmt.Errorf("daemon: bootstrap: create the store: %w", err)
	}
	if err := c.bootstrap(id, auth, fingerprint, s, now); err != nil {
		return errors.Join(err, c.closeFailedBootstrap(s))
	}
	c.eligibility.ExemptInit()
	return nil
}

// closeFailedBootstrap closes what a Bootstrap that failed leaves open: s,
// the store it made, and the store this node holds, if it holds one. Once
// the founding store's compaction has reopened it (sealFoundingStore), that
// is another store, and s is closed already, which closing again does not
// change (store.Store.Close).
func (c *Core) closeFailedBootstrap(s *store.Store) error {
	err := s.Close()
	if h := c.held.Swap(nil); h != nil && h.store != s {
		err = errors.Join(err, h.store.Close())
	}
	return err
}

// bootstrap is Bootstrap from step 3 on, with the empty store s, and leaves
// the Core a member.
func (c *Core) bootstrap(id *nodefiles.Identity, auth authorities, fingerprint string, s *store.Store, now time.Time) error {
	recs, err := c.foundingRecords(id, auth, fingerprint)
	if err != nil {
		return err
	}
	stamps := hlc.New(id.ID, c.cfg.Clock, hlc.Stamp{})
	for _, r := range recs {
		if _, err := put(s, stamps, r); err != nil {
			return err
		}
	}
	certs, err := auth.sign(id.ID, c.cfg.Hostname, id.CertKey.PublicKey(), &id.WebKey.PublicKey, now)
	if err != nil {
		return err
	}
	if err := nodefiles.SaveCerts(c.cfg.DataDir, certs); err != nil {
		return err
	}
	if err := nodefiles.SavePriority(c.cfg.DataDir, bootstrapPriority); err != nil {
		return err
	}
	local, err := nodefiles.LoadLocal(c.cfg.DataDir)
	if err != nil {
		return err
	}
	if err := c.load(id, local, certs, s, stamps); err != nil {
		return err
	}
	return c.sealFoundingStore()
}

// foundingRecords returns the records of Bootstrap's steps 3 to 5, in that
// order: a new data key's wrap for node id, the setting that makes the key
// current, id's APPROVED node record, and both CA keys sealed under the key.
func (c *Core) foundingRecords(id *nodefiles.Identity, auth authorities, fingerprint string) ([]store.Record, error) {
	keys, err := id.PublicKeys()
	if err != nil {
		return nil, err
	}
	dk := secrets.NewDataKey()
	wrapKey, wrap, err := secrets.WrapRecord(dk, fingerprint, id.ID, id.WrapKey.PublicKey())
	if err != nil {
		return nil, err
	}
	currentKey, err := proto.Marshal(&pb.SettingRecord{Name: records.SettingCurrentDataKey, Value: dk.ID})
	if err != nil {
		return nil, fmt.Errorf("daemon: bootstrap: encode setting %q: %w", records.SettingCurrentDataKey, err)
	}
	ownRecord, err := proto.Marshal(&pb.NodeRecord{
		Id:            id.ID.String(),
		Name:          id.Name,
		Hostname:      c.cfg.Hostname,
		CertPublicKey: keys.Cert,
		WrapPublicKey: keys.Wrap,
		WebPublicKey:  keys.Web,
		State:         pb.NodeState_NODE_STATE_APPROVED,
		Priority:      bootstrapPriority,
		Facts:         c.cfg.Facts,
		DataLevel:     c.cfg.DataLevel,
	})
	if err != nil {
		return nil, fmt.Errorf("daemon: bootstrap: encode this node's record: %w", err)
	}
	caKeyDER, err := x509.MarshalPKCS8PrivateKey(auth.caKey)
	if err != nil {
		return nil, fmt.Errorf("daemon: bootstrap: encode the cluster CA key: %w", err)
	}
	caSecretKey, caSecret, err := secrets.SealRecord(dk, secrets.SecretCAKey, caKeyDER)
	if err != nil {
		return nil, err
	}
	webCAKeyDER, err := x509.MarshalPKCS8PrivateKey(auth.webCAKey)
	if err != nil {
		return nil, fmt.Errorf("daemon: bootstrap: encode the web CA key: %w", err)
	}
	webCASecretKey, webCASecret, err := secrets.SealRecord(dk, secrets.SecretWebCAKey, webCAKeyDER)
	if err != nil {
		return nil, err
	}
	return []store.Record{
		{Key: wrapKey, Value: wrap},
		{Key: store.Key{Kind: store.KindSetting, ID: records.SettingCurrentDataKey}, Value: currentKey},
		{Key: nodeKey(id.ID), Value: ownRecord},
		{Key: caSecretKey, Value: caSecret},
		{Key: webCASecretKey, Value: webCASecret},
	}, nil
}

// IssueCerts signs a node certificate and a web certificate for node id,
// for the public keys its APPROVED node record holds, naming hostname, and
// returns them with both CA certificates. Only the leader issues
// certificates, with the CA keys it opens from the store (spec §9).
func (c *Core) IssueCerts(id uuid.UUID, hostname string) (nodefiles.Certs, error) {
	if err := c.requireMember("IssueCerts").CheckLeading(); err != nil {
		return nodefiles.Certs{}, err
	}
	h := c.heldStore("IssueCerts") // a node that leads holds a store
	rec, ok, err := records.Node(h.store, id)
	if err != nil {
		return nodefiles.Certs{}, err
	}
	if !ok || rec.GetState() != pb.NodeState_NODE_STATE_APPROVED {
		return nodefiles.Certs{}, fmt.Errorf("daemon: issue certificates for node %s: it is not an approved member", id)
	}
	certKey, err := records.CertPublicKey(rec)
	if err != nil {
		return nodefiles.Certs{}, err
	}
	webKey, err := records.WebPublicKey(rec)
	if err != nil {
		return nodefiles.Certs{}, err
	}
	auth, err := c.openAuthorities(h)
	if err != nil {
		return nodefiles.Certs{}, err
	}
	return auth.sign(id, hostname, certKey, webKey, c.cfg.Clock.Now())
}

// authorities are the cluster CA and the web CA, with their keys.
type authorities struct {
	caPEM    []byte
	caKey    *mldsa.PrivateKey
	webCAPEM []byte
	webCAKey *ecdsa.PrivateKey
}

// newAuthorities creates the two CAs of a new cluster.
func newAuthorities(now time.Time) (authorities, error) {
	caPEM, caKey, err := ca.Create(now)
	if err != nil {
		return authorities{}, err
	}
	webCAPEM, webCAKey, err := ca.CreateWebCA(now)
	if err != nil {
		return authorities{}, err
	}
	return authorities{caPEM: caPEM, caKey: caKey, webCAPEM: webCAPEM, webCAKey: webCAKey}, nil
}

// openAuthorities returns the cluster's CAs: the certificates this node
// holds, and the keys it opens from their secrets in h, its store.
func (c *Core) openAuthorities(h *holding) (authorities, error) {
	caKey, err := openPrivateKey[*mldsa.PrivateKey](h, secrets.SecretCAKey)
	if err != nil {
		return authorities{}, err
	}
	webCAKey, err := openPrivateKey[*ecdsa.PrivateKey](h, secrets.SecretWebCAKey)
	if err != nil {
		return authorities{}, err
	}
	caPEM, webCAPEM := c.CACertificates()
	return authorities{caPEM: caPEM, caKey: caKey, webCAPEM: webCAPEM, webCAKey: webCAKey}, nil
}

// openPrivateKey opens the secret called name in h, a PKCS#8 private key,
// which must be a K.
func openPrivateKey[K any](h *holding, name string) (K, error) {
	var zero K
	der, err := h.keyring.OpenSecret(h.store, name)
	if err != nil {
		return zero, err
	}
	key, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return zero, fmt.Errorf("daemon: the key in secret %q: %w", name, err)
	}
	k, ok := key.(K)
	if !ok {
		return zero, fmt.Errorf("daemon: secret %q holds a %T, want a %T", name, key, zero)
	}
	return k, nil
}

// sign issues node id's node certificate, for certKey, and its web
// certificate, for webKey, naming hostname, and returns them with both CA
// certificates.
func (a authorities) sign(id uuid.UUID, hostname string, certKey *mldsa.PublicKey, webKey *ecdsa.PublicKey, now time.Time) (nodefiles.Certs, error) {
	node, err := ca.SignNode(a.caPEM, a.caKey, certKey, id, hostname, now)
	if err != nil {
		return nodefiles.Certs{}, err
	}
	web, err := ca.SignWeb(a.webCAPEM, a.webCAKey, webKey, id, hostname, now)
	if err != nil {
		return nodefiles.Certs{}, err
	}
	return nodefiles.Certs{Node: node, Web: web, CA: a.caPEM, WebCA: a.webCAPEM}, nil
}
