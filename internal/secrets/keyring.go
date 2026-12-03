package secrets

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// ErrNoKey reports a data key this node holds no wrap for.
var ErrNoKey = errors.New("secrets: data key not held")

// Keyring holds the data keys this node can unwrap. A Keyring, or a pointer
// to one, shows as the sorted IDs of the keys it holds when printed with fmt
// (every verb but %T and %p) or logged with log/slog, and never shows the keys
// themselves.
type Keyring struct {
	id      *nodefiles.Identity
	cluster string
	held    *heldKeys
}

// heldKeys is a Keyring's mutable state. It sits behind a pointer so a
// Keyring value holds no lock and no key: Format and LogValue can then take
// value receivers, which puts them in the method sets of both Keyring and
// *Keyring, and even %p on a Keyring value, which makes fmt print the fields,
// shows no key.
type heldKeys struct {
	refresh sync.Mutex // serializes Refresh, so an older listing never replaces a newer one

	mu   sync.RWMutex
	keys map[string]DataKey
}

// NewKeyring returns an empty keyring for the node; call Refresh to fill it.
// cluster is the cluster's identity, the CA certificate fingerprint, which
// every wrap is bound to.
func NewKeyring(id *nodefiles.Identity, cluster string) *Keyring {
	return &Keyring{id: id, cluster: cluster, held: &heldKeys{keys: map[string]DataKey{}}}
}

// Format writes the sorted IDs of the held keys, as fmt prints a []string,
// whatever the verb and flags.
func (k Keyring) Format(f fmt.State, _ rune) { fmt.Fprint(f, k.heldIDs()) }

// LogValue is the sorted IDs of the held keys, as a []string.
func (k Keyring) LogValue() slog.Value { return slog.AnyValue(k.heldIDs()) }

// heldIDs returns the sorted IDs of the held keys.
func (k Keyring) heldIDs() []string {
	k.held.mu.RLock()
	defer k.held.mu.RUnlock()
	return slices.Sorted(maps.Keys(k.held.keys))
}

// Refresh replaces the held keys with those of every key-wrap record
// addressed to this node; on error the held keys are unchanged. A wrap whose
// node ID is not a UUID is an error naming the record. A wrap for this node
// that does not unwrap means corruption or tampering, and is an error naming
// the key. Wraps for other nodes are ignored.
func (k *Keyring) Refresh(s *store.Store) error {
	k.held.refresh.Lock()
	defer k.held.refresh.Unlock()
	wraps, err := records.KeyWraps(s)
	if err != nil {
		return err
	}
	held := map[string]DataKey{}
	for _, w := range wraps {
		node, err := uuid.Parse(w.GetNodeId())
		if err != nil {
			return fmt.Errorf("secrets: key wrap for data key %s names node %q, which is not a UUID: %w", w.GetDataKeyId(), w.GetNodeId(), err)
		}
		if node != k.id.ID {
			continue
		}
		dk, err := Unwrap(w.GetWrapped(), k.id.WrapKey, WrapContext{Cluster: k.cluster, KeyID: w.GetDataKeyId(), Node: k.id.ID})
		if err != nil {
			return fmt.Errorf("secrets: key wrap for data key %s addressed to this node is unusable: %w", w.GetDataKeyId(), err)
		}
		held[dk.ID] = dk
	}
	k.held.mu.Lock()
	defer k.held.mu.Unlock()
	k.held.keys = held
	return nil
}

// Get returns the held data key with the given ID, or ErrNoKey.
func (k *Keyring) Get(keyID string) (DataKey, error) {
	k.held.mu.RLock()
	defer k.held.mu.RUnlock()
	dk, ok := k.held.keys[keyID]
	if !ok {
		return DataKey{}, fmt.Errorf("%w: %s", ErrNoKey, keyID)
	}
	return dk, nil
}

// Current returns the data key the cluster settings name as current. It is an
// error if the setting is unset or empty, and ErrNoKey if this node does not
// hold the key.
func (k *Keyring) Current(s *store.Store) (DataKey, error) {
	keyID, ok, err := records.Setting(s, records.SettingCurrentDataKey)
	if err != nil {
		return DataKey{}, err
	}
	if !ok {
		return DataKey{}, fmt.Errorf("secrets: setting %q is unset", records.SettingCurrentDataKey)
	}
	if keyID == "" {
		return DataKey{}, fmt.Errorf("secrets: setting %q is empty", records.SettingCurrentDataKey)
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
