package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// The values of the containers' secrets: each is sealed under the KV key
// of the data key its record names (secrets.SealValue), as a file of the
// KV named by a value ID of its own, which the secret's record names in
// place of the value. A node that holds the store writes a new value to
// the KV before the record that names it (storeSecretValue), and reads one
// through its record (secretValue).

// errNoSecret is wrapped by the error of a lookup of a secret that no
// record has.
var errNoSecret = errors.New("daemon: no secret has that name")

// errValueLost is wrapped by the error of a lookup of a secret whose record
// names a file the KV no longer holds, as a value written while no other
// copy was connected, whose copy in charge was then lost: "the value of
// <name> is lost: set it again", the error's whole text (valueLost).
var errValueLost = errors.New("is lost: set it again")

// valueLost is the error of a lookup of the secret name whose value the KV
// lost (errValueLost).
func valueLost(name string) error { return fmt.Errorf("the value of %s %w", name, errValueLost) }

// storeSecretValue seals value as the new value of the container's secret
// name, under the cluster's current data key, puts it in the KV as the file
// of a new value ID, and returns the secret record that names it, for the
// caller to write once it returns: the API, for a Set, and for a
// container's Create or Update with values (api.Node.StoreSecretValue). It
// returns once the KV holds the file as durably as a Synced write is, so no
// record is written that names a value the KV lacks. A Put that fails, for
// any reason, is Unavailable, kvAway, as the API answers it, and is logged
// at Warn with its cause. A value whose record is never written stays in
// the KV until the leader's sweep deletes it (kvSweep.once).
func (c *Core) storeSecretValue(ctx context.Context, name string, value []byte) (store.Record, error) {
	var dk secrets.DataKey
	err := c.WithStore(func(s *store.Store, k *secrets.Keyring) (err error) {
		dk, err = k.Current(s)
		return err
	})
	if err != nil {
		return store.Record{}, err
	}
	valueID := records.NewValueID()
	sealed, err := secrets.SealValue(dk, name, valueID, value)
	if err != nil {
		return store.Record{}, err
	}
	if err := c.kv().Put(ctx, valueID, sealed); err != nil {
		c.cfg.Log.Warn("putting a secret's new value in the secret store failed: it is not set", "secret", name, "err", err)
		return store.Record{}, connect.NewError(connect.CodeUnavailable, kvAway).WithCause(err)
	}
	k, rec, err := secrets.ValueRecord(dk, name, valueID)
	if err != nil {
		return store.Record{}, err
	}
	return store.Record{Key: k, Value: rec}, nil
}

// secretValue returns the value of the container's secret name, opened,
// and its value ID, as a node that holds the store reads it: the secret's
// record from its store, the file the record names from the KV, opened
// with the data key the record names. A failure is logged, once per secret
// until its error changes (logLookup). It is an error wrapping
// errNoSecret if no record has the name; errValueLost (valueLost) if the
// KV holds no file of the value ID; wrapping errKVUnavailable if the KV
// can't be reached; wrapping secrets.ErrNoKey if this node holds no wrap of
// the data key the record names, as a node just promoted has until its
// wraps come; and ErrNoStore while the node holds no store, as while it
// compacts it.
func (c *Core) secretValue(ctx context.Context, name string) (value []byte, valueID string, err error) {
	value, valueID, err = c.readSecretValue(ctx, name)
	c.secretValues.logLookup(name, err)
	return value, valueID, err
}

// readSecretValue is secretValue, without the log. It holds the node's role
// only to read the record and the key, never while it calls the KV.
func (c *Core) readSecretValue(ctx context.Context, name string) ([]byte, string, error) {
	var ref valueRef
	err := c.WithStore(func(s *store.Store, k *secrets.Keyring) (err error) {
		ref, err = valueRefOf(s, k, name)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	sealed, err := c.kv().Get(ctx, ref.valueID)
	switch {
	case errors.Is(err, errKVNoFile):
		return nil, "", valueLost(name)
	case errors.Is(err, errKVUnavailable):
		return nil, "", err
	case err != nil:
		return nil, "", fmt.Errorf("%w: %w", errKVUnavailable, err)
	}
	value, err := secrets.OpenValue(ref.dk, name, ref.valueID, sealed)
	if err != nil {
		return nil, "", err
	}
	return value, ref.valueID, nil
}

// valueRef is what a container secret's record names: the ID of its
// value, and the data key the value is sealed under.
type valueRef struct {
	valueID string
	dk      secrets.DataKey
}

// valueRefOf reads the record of the container's secret name from s, and
// the data key it names from k.
func valueRefOf(s *store.Store, k *secrets.Keyring, name string) (valueRef, error) {
	r, ok, err := s.Get(records.SecretKey(name))
	if err != nil {
		return valueRef{}, err
	}
	if !ok {
		return valueRef{}, fmt.Errorf("%w: %s", errNoSecret, name)
	}
	rec, err := records.CheckedSecret(r)
	if err != nil {
		return valueRef{}, err
	}
	if rec.GetSystem() {
		return valueRef{}, fmt.Errorf("daemon: %s is one of the cluster's own secrets, which no container names", name)
	}
	dk, err := k.Get(rec.GetDataKeyId())
	if err != nil {
		return valueRef{}, fmt.Errorf("daemon: open the value of %s: %w", name, err)
	}
	return valueRef{valueID: rec.GetValueId(), dk: dk}, nil
}

// secretValues is the values of the secrets that this node's containers
// name, as its reconciler and its local socket have them
// (workload.SecretValues), for the node's life, through every role change.
// A node that holds a store reads each from the KV at each call
// (secretValue), and keeps none. A worker, which holds neither, keeps those
// of the latest member list it took (take), in memory alone, never on disk
// (memberCache saves the members alone). It is safe to use from several
// goroutines at once.
type secretValues struct {
	c *Core
	// lookups logs the failures of secretValue, by secret, at Error; waits,
	// at Info, the values that wait for a wrap of the data key they are
	// sealed under (logLookup).
	lookups, waits *failurelog.Log[string]

	mu     sync.Mutex
	listed map[string]join.SecretValue // a worker's, by name: none on a node that holds a store
}

func newSecretValues(c *Core, log *slog.Logger) *secretValues {
	return &secretValues{
		c:       c,
		lookups: failurelog.New[string](log, slog.LevelError, "secret"),
		waits:   failurelog.New[string](log, slog.LevelInfo, "secret"),
	}
}

// logLookup logs err, the outcome of a lookup of the secret name
// (secretValue), once until its error changes. A value that waits for a
// wrap of its data key, as a node just promoted has until its wraps come,
// is logged at Info: the wait is expected, and a wrap that does not unwrap
// is logged at Error itself (reportUnusable). A secret no record has is no
// failure, nor a lookup while the node holds no store for a moment, as
// while it compacts it: the node logs the compaction. Any other failure is
// logged at Error.
func (v *secretValues) logLookup(name string, err error) {
	switch {
	case err == nil:
		v.waits.Recovered(name, "the secret's data key came: its value opens")
		v.lookups.Recovered(name, "the secret's value can be read again")
	case errors.Is(err, errNoSecret), errors.Is(err, ErrNoStore):
	case errors.Is(err, secrets.ErrNoKey):
		v.waits.Failed(name, "a secret's value waits for its data key: the containers that name it wait too", err)
	default:
		v.lookups.Failed(name, "a secret's value can't be had: the containers that name it wait for it", err)
	}
}

// Value returns the value of the secret name, and its value ID; ok is false
// if this node has none. On a node that holds a store, that is each
// failure of secretValue, which logs it.
func (v *secretValues) Value(name string) (value []byte, valueID string, ok bool) {
	if !v.c.holdsStore() {
		v.mu.Lock()
		defer v.mu.Unlock()
		listed, ok := v.listed[name]
		return listed.Value, listed.ValueID, ok
	}
	value, valueID, err := v.c.secretValue(context.Background(), name)
	return value, valueID, err == nil
}

// take keeps values, those of a worker's latest member list, in place of the
// last list's: a value the new list lacks is gone. nil keeps none, as a node
// that has come to hold a store keeps none.
func (v *secretValues) take(values map[string]join.SecretValue) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.listed = values
}

// ListedSecretValue is secretValue, as a worker's member list carries the
// values of its containers' secrets (join.Deps): ok is false, with no
// error, for a secret that no record has, or whose value the KV lost,
// which the list leaves out, so the containers that name it wait for it.
func (c *Core) ListedSecretValue(ctx context.Context, name string) (value []byte, valueID string, ok bool, err error) {
	value, valueID, err = c.secretValue(ctx, name)
	switch {
	case errors.Is(err, errNoSecret), errors.Is(err, errValueLost):
		return nil, "", false, nil
	case err != nil:
		return nil, "", false, err
	}
	return value, valueID, true, nil
}
