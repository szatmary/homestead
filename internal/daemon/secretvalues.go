package daemon

import (
	"errors"
	"log/slog"
	"sync"

	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// secretValues is the values of the secrets that this node's containers
// name, as its reconciler and its local socket have them
// (workload.SecretValues), for the node's life, through every role change.
// A node that holds a store opens each from its store, with its keyring, at
// each call, and keeps none. A worker, which holds neither, keeps those of
// the latest member list it took (take), in memory alone, never on disk
// (memberCache saves the members alone). It is safe to use from several
// goroutines at once.
type secretValues struct {
	c *Core
	// opens logs the failures to open a value from the store, by secret, at
	// Error; waits, at Info, the values that wait for a wrap of the data key
	// they are sealed under (Value).
	opens, waits *failurelog.Log[string]

	mu     sync.Mutex
	listed map[string]join.SecretValue // a worker's, by name: none on a node that holds a store
}

func newSecretValues(c *Core, log *slog.Logger) *secretValues {
	return &secretValues{
		c:     c,
		opens: failurelog.New[string](log, slog.LevelError, "secret"),
		waits: failurelog.New[string](log, slog.LevelInfo, "secret"),
	}
}

// Value returns the value of the secret name, and the version of its
// record; ok is false if this node has none. On a node that holds a store,
// a value it can't open is none, and the failure is logged, once until its
// error changes. One sealed under a data key the node holds no wrap of yet,
// as a node just promoted has until its wraps come, is logged at Info: the
// wait is expected, and a wrap that does not unwrap is logged at Error
// itself (reportUnusable). A value read while the node holds no store for a
// moment, as while it compacts it, is none too, and not logged: the node
// logs the compaction.
func (v *secretValues) Value(name string) (value []byte, version string, ok bool) {
	if !v.c.holdsStore() {
		v.mu.Lock()
		defer v.mu.Unlock()
		listed, ok := v.listed[name]
		return listed.Value, listed.Version, ok
	}
	err := v.c.WithStore(func(s *store.Store, k *secrets.Keyring) (err error) {
		value, version, ok, err = k.LookupSecret(s, name)
		return err
	})
	switch {
	case errors.Is(err, ErrNoStore):
		return nil, "", false
	case errors.Is(err, secrets.ErrNoKey):
		v.waits.Failed(name, "a secret's value waits for its data key: the containers that name it wait too", err)
		return nil, "", false
	case err != nil:
		v.opens.Failed(name, "opening a secret's value failed: the containers that name it wait for it", err)
		return nil, "", false
	}
	v.waits.Recovered(name, "the secret's data key came: its value opens")
	v.opens.Recovered(name, "opening the secret's value works again")
	return value, version, ok
}

// take keeps values, those of a worker's latest member list, in place of the
// last list's: a value the new list lacks is gone. nil keeps none, as a node
// that has come to hold a store keeps none.
func (v *secretValues) take(values map[string]join.SecretValue) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.listed = values
}
