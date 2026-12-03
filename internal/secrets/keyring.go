package secrets

import (
	"errors"
	"fmt"
	"sync"

	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// ErrNoKey reports a data key this node holds no wrap for.
var ErrNoKey = errors.New("secrets: data key not held")

// Keyring holds the data keys this node can unwrap.
type Keyring struct {
	id      *nodefiles.Identity
	cluster string

	mu   sync.RWMutex
	keys map[string]DataKey
}

// NewKeyring returns an empty keyring for the node; call Refresh to fill it.
func NewKeyring(id *nodefiles.Identity, cluster string) *Keyring {
	return &Keyring{id: id, cluster: cluster, keys: map[string]DataKey{}}
}

// Refresh unwraps every key-wrap record addressed to this node. A wrap for
// this node that does not unwrap means corruption or tampering, and is an
// error naming the key. Wraps for other nodes are ignored.
func (k *Keyring) Refresh(s *store.Store) error {
	wraps, err := records.KeyWraps(s)
	if err != nil {
		return err
	}
	held := map[string]DataKey{}
	for _, w := range wraps {
		if w.GetNodeId() != k.id.ID.String() {
			continue
		}
		dk, err := Unwrap(w.GetWrapped(), k.id.WrapKey, WrapContext{Cluster: k.cluster, KeyID: w.GetDataKeyId(), Node: k.id.ID})
		if err != nil {
			return fmt.Errorf("secrets: key wrap for data key %s addressed to this node is unusable: %w", w.GetDataKeyId(), err)
		}
		held[dk.ID] = dk
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.keys = held
	return nil
}

// Get returns the held data key with the given ID, or ErrNoKey.
func (k *Keyring) Get(keyID string) (DataKey, error) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	dk, ok := k.keys[keyID]
	if !ok {
		return DataKey{}, fmt.Errorf("%w: %s", ErrNoKey, keyID)
	}
	return dk, nil
}

// Current returns the data key the cluster settings name as current. It is an
// error if the setting is unset, and ErrNoKey if this node does not hold it.
func (k *Keyring) Current(s *store.Store) (DataKey, error) {
	keyID, ok, err := records.Setting(s, records.SettingCurrentDataKey)
	if err != nil {
		return DataKey{}, err
	}
	if !ok {
		return DataKey{}, fmt.Errorf("secrets: setting %q is unset", records.SettingCurrentDataKey)
	}
	return k.Get(keyID)
}

// OpenSecret decrypts the named secret with the data key its record names.
// The value never leaves the daemon; no API exposes this.
func (k *Keyring) OpenSecret(s *store.Store, name string) ([]byte, error) {
	rec, ok, err := records.Secret(s, name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("secrets: no secret named %q", name)
	}
	dk, err := k.Get(rec.GetDataKeyId())
	if err != nil {
		return nil, fmt.Errorf("secrets: open %q: %w", name, err)
	}
	return Open(dk, name, rec.GetSealed())
}
