package daemon

import (
	"context"
	"errors"

	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// newKVSweep returns the sweep of the KV, over s, the store this node holds:
// of each file that no secret record in s names, as the value of a secret
// deleted, or set again, or one whose record was never written after its
// Put. One that no record names yet may be a value whose record is still to
// be written (storeSecretValue). A sweep judges a file by its sweeps alone,
// which this node's clock spaces, and never by the file's time, which the
// clock of another node gave it.
func (c *Core) newKVSweep(s *store.Store) *sweep[string] {
	return &sweep[string]{
		c:    c,
		what: "the secret store's sweep",
		of:   "the values no secret names",
		list: c.kv().List,
		named: func() (func(string) bool, error) {
			named, err := namedValueIDs(s)
			return func(id string) bool { return named[id] }, err
		},
		// A file gone by now is no failure, as another sweep, the last
		// leader's, took it.
		delete: func(ctx context.Context, id string) (bool, error) {
			err := c.kv().Delete(ctx, id)
			if errors.Is(err, errKVNoFile) {
				return false, nil
			}
			return err == nil, err
		},
	}
}

// namedValueIDs returns the value ID that each secret record in s holds.
func namedValueIDs(s *store.Store) (map[string]bool, error) {
	recs, err := s.List(store.KindSecret)
	if err != nil {
		return nil, err
	}
	named := make(map[string]bool, len(recs))
	for _, r := range recs {
		rec, err := records.CheckedSecret(r)
		if err != nil {
			return nil, err
		}
		if id := rec.GetValueId(); id != "" {
			named[id] = true
		}
	}
	return named, nil
}
