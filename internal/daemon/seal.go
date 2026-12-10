package daemon

import (
	"context"
	"errors"
	"fmt"

	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// Sealing the store at rest (spec §7.6, §7.7). While this node holds the
// current data key, its store seals each value as it keeps it
// (refreshKeyring). What it kept plain before then, as before an update to
// this version, or before its wrap of the key arrived, it seals in place
// once it holds the key (sealStore). Sealing in place leaves the plain values
// in the file's free pages, so the node then compacts the file, between runs
// of its tasks (compaction).

// sealStore seals h, the store this node holds, until ctx ends: as it starts,
// and each time refreshKeyring wakes it, it seals in place the values that
// the store kept plain, if this node holds the current data key
// (sealInPlace). Once the store's compaction is due, as sealing a value in
// place makes it, sealStore returns the compaction, which ends the run: Run
// makes it between runs (compaction). The mark that says it is due is kept in
// the store's file, so a node that stops before it compacts compacts as it
// starts again. A store it cannot seal, or whose mark it cannot read, is an
// error, which ends the run.
func (c *Core) sealStore(ctx context.Context, h *holding) error {
	for {
		select {
		case <-c.sealDue: // this pass covers the refreshes before it
		default:
		}
		if err := c.sealInPlace(h); err != nil {
			return err
		}
		due, err := h.store.CompactionDue()
		if err != nil {
			return fmt.Errorf("daemon: read whether the store's compaction is due: %w", err)
		}
		if due {
			return c.compaction()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-c.sealDue:
		}
	}
}

// sealInPlace seals in place the values of h's store that it kept plain
// (store.SealInPlace), if the store seals, as it does while this node holds
// the current data key, and logs at Info how many it sealed, if any. It holds
// keyringMu, under which refreshKeyring sets the store's sealer, so that no
// refresh removes the sealer meanwhile.
func (c *Core) sealInPlace(h *holding) error {
	c.keyringMu.Lock()
	defer c.keyringMu.Unlock()
	if !h.store.Sealing() {
		return nil
	}
	sealed, err := h.store.SealInPlace()
	if err != nil {
		return fmt.Errorf("daemon: seal in place the values the store kept plain: %w", err)
	}
	if sealed > 0 {
		c.cfg.Log.Info("this node holds the data key: it sealed in place the values its store kept plain, and compacts the store next", "values", sealed)
	}
	return nil
}

// compact is store.Compact. A test replaces it to hold a compaction part way.
var compact = store.Compact

// compaction is the compaction of this node's store (store.Compact), which
// drops from its file the plain values that sealing in place left in free
// pages. Run makes it between runs of the node's tasks, as it does a role
// change (roleChange): it releases the store, closes it, compacts its file,
// and opens and holds it again, as NewCore does, which fills the keyring, and
// sets the store's sealer, from the store again (hold). The store holds the
// same records, with the same stamps, before and after. Meanwhile a call
// that finds no store says the node is compacting it (releaseToCompact).
func (c *Core) compaction() *roleChange {
	return &roleChange{what: "compaction of the store", make: func() error {
		h := c.releaseToCompact()
		// Cleared once the store is held again, or once the compaction
		// fails: that ends the node's run, so the node then holds no store
		// because it stops, as ErrNoStore says.
		defer c.compacting.Store(false)
		if err := h.store.Close(); err != nil {
			return fmt.Errorf("close the store: %w", err)
		}
		if err := compact(nodefiles.StorePath(c.cfg.DataDir), nodefiles.StoreCompactPath(c.cfg.DataDir)); err != nil {
			return err
		}
		s, stamps, err := c.openStore(c.id.ID)
		if err != nil {
			return err
		}
		if err := c.hold(c.id, s, stamps); err != nil {
			return err
		}
		c.cfg.Log.Info("this node compacted its store: the plain values it sealed in place are gone from the file")
		return nil
	}}
}

// openable returns an error if s keeps a value sealed and holds no sealer
// to open it with, as a node's store does once the node's own wrap of the
// current data key no longer unwraps (refreshKeyring): such a node does not
// start (spec §7.7). It looks at the headers alone (store.FirstSealed), so
// it decides from the store as a whole, not from whichever sealed record the
// node happens to read first. The error names the first sealed record, the
// current data key, and the remedy.
func openable(s *store.Store) error {
	if s.Sealing() {
		return nil
	}
	k, ok, err := s.FirstSealed()
	if err != nil {
		return fmt.Errorf("daemon: look for a value the store keeps sealed: %w", err)
	}
	if !ok {
		return nil
	}
	sealed := fmt.Errorf("%w: %s/%s", store.ErrNoSealer, k.Kind, k.ID)
	keyID, set, err := records.Setting(s, records.SettingCurrentDataKey)
	switch {
	case err != nil:
		return errors.Join(sealed, fmt.Errorf("daemon: read which data key is current, of which this node holds no usable wrap: %w", err))
	case !set:
		return fmt.Errorf("daemon: the store keeps values sealed, but setting %q, which names the data key a node seals with, is unset: %w", records.SettingCurrentDataKey, sealed)
	}
	return fmt.Errorf("daemon: this node holds no usable wrap of data key %s, the cluster's current key, so it cannot open the values its store keeps sealed; remove the node on the web page and join it again: %w", keyID, sealed)
}
