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

// UnusableWrap is a key wrap addressed to this node that does not unwrap:
// corrupt, tampered with, or made with another node's key. Only its
// addressee can tell, so no check at intake catches it. Its data key is not
// held, and a secret under that key does not open (ErrNoKey).
type UnusableWrap struct {
	KeyID string // the data key the wrap holds
	Err   error  // why it does not unwrap
}

// Refresh replaces the held keys with those of every key-wrap record
// addressed to this node, and returns the wraps for this node that do not
// unwrap. It leaves their keys out and holds every other: one bad wrap must
// not cost the node the rest of its keys. Wraps for other nodes are ignored.
// It is an error, and the held keys are unchanged, only if the store cannot
// be read, or a key-wrap record does not pass records.Check, which intake
// makes unreachable.
func (k *Keyring) Refresh(s *store.Store) ([]UnusableWrap, error) {
	k.held.refresh.Lock()
	defer k.held.refresh.Unlock()
	wraps, err := records.KeyWraps(s)
	if err != nil {
		return nil, err
	}
	held := map[string]DataKey{}
	var unusable []UnusableWrap
	for _, w := range wraps {
		// records.KeyWraps checked that the node ID is a UUID.
		if uuid.MustParse(w.GetNodeId()) != k.id.ID {
			continue
		}
		dk, err := unwrap(w.GetWrapped(), k.id.WrapKey, wrapContext{Cluster: k.cluster, KeyID: w.GetDataKeyId(), Node: k.id.ID})
		if err != nil {
			unusable = append(unusable, UnusableWrap{KeyID: w.GetDataKeyId(), Err: err})
			continue
		}
		held[dk.ID] = dk
	}
	k.held.mu.Lock()
	defer k.held.mu.Unlock()
	k.held.keys = held
	return unusable, nil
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

// HeldCurrent returns the data key the cluster settings name as current, and
// whether the keyring holds it: false while the setting is unset, or names a
// key this node holds no usable wrap of (ErrNoKey). It reads the setting
// once, so the key it returns is the one it says it holds. Any other error,
// as from a store that cannot be read, is returned.
func (k *Keyring) HeldCurrent(s *store.Store) (DataKey, bool, error) {
	keyID, ok, err := records.Setting(s, records.SettingCurrentDataKey)
	if err != nil || !ok {
		return DataKey{}, false, err
	}
	switch dk, err := k.Get(keyID); {
	case err == nil:
		return dk, true, nil
	case errors.Is(err, ErrNoKey):
		return DataKey{}, false, nil
	default:
		return DataKey{}, false, err
	}
}

// OpenSecret decrypts the named secret, one of the cluster's own, with the
// data key its record names. It is an error if there is no such secret. The
// value never leaves the daemon; no API exposes this.
func (k *Keyring) OpenSecret(s *store.Store, name string) ([]byte, error) {
	value, ok, err := k.LookupSecret(s, name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("secrets: no secret named %q", name)
	}
	return value, nil
}

// LookupSecret decrypts the named secret as OpenSecret does; ok is false if
// there is no such secret. A caller that treats a missing secret as a
// state, not a fault, uses it. A container's secret, whose record holds no
// value, is an error: the KV keeps its value (OpenValue).
func (k *Keyring) LookupSecret(s *store.Store, name string) (value []byte, ok bool, err error) {
	r, ok, err := s.Get(records.SecretKey(name))
	if err != nil || !ok {
		return nil, false, err
	}
	rec, err := records.CheckedSecret(r)
	if err != nil {
		return nil, false, err
	}
	if !rec.GetSystem() {
		return nil, false, fmt.Errorf("secrets: %q is a container's secret: the KV keeps its value, which its record names", name)
	}
	dk, err := k.Get(rec.GetDataKeyId())
	if err != nil {
		return nil, false, fmt.Errorf("secrets: open %q: %w", name, err)
	}
	value, err = Open(dk, name, rec.GetSealed())
	if err != nil {
		return nil, false, err
	}
	return value, true, nil
}
