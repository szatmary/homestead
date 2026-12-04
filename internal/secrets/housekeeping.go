package secrets

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// Housekeeper keeps the key wraps in the store in step with the cluster's
// leader-eligible nodes (spec §8, "Keeping wraps consistent"). The leader
// runs it. After init, which wraps the data key for the first node, it is the
// only writer of wraps: promotion, demotion and removal all rely on it.
type Housekeeper struct {
	Store *store.Store
	// Keyring is the leader's, which holds the data key to wrap.
	Keyring *Keyring
	// Cluster is the cluster's identity, the CA certificate fingerprint, which
	// every wrap is bound to.
	Cluster string
	// Write and Delete are the leader's write path, which takes only records
	// that records.Check accepts, and only while the node leads.
	Write  func(k store.Key, value []byte, sticky bool) error
	Delete func(k store.Key) error
}

// Run makes the key wraps in the store match the leader-eligible nodes, the
// nodes that records.CheckReplicator accepts, in two steps:
//  1. it wraps the current data key for each leader-eligible node that has
//     no live wrap of it;
//  2. it deletes every wrap of any other node: one that is not
//     leader-eligible, or that the store holds no node record of.
//
// It never replaces a wrap that is there: wraps are randomized, so a fresh
// one never equals the stored one. Run is therefore idempotent: run again
// over the store it left, it writes and deletes nothing.
//
// The first error ends the run, and Run returns it. Nodes and wraps are taken
// in store order, so a run over the same store fails the same way. If the
// leader does not hold the current data key, Run writes and deletes nothing,
// and returns Keyring.Current's error, which names the key. A run whose
// context ends stops before its next write or delete, and returns the
// context's error.
func (h *Housekeeper) Run(ctx context.Context) error {
	dk, err := h.Keyring.Current(h.Store)
	if err != nil {
		return err
	}
	eligible, err := leaderEligible(h.Store)
	if err != nil {
		return err
	}
	wraps, err := records.KeyWraps(h.Store)
	if err != nil {
		return err
	}
	if err := h.wrapMissing(ctx, dk, eligible, wraps); err != nil {
		return err
	}
	return h.deleteOthers(ctx, eligible, wraps)
}

// eligibleNode is a leader-eligible node: its UUID, and its wrapping public
// key as its node record holds it.
type eligibleNode struct {
	id            uuid.UUID
	wrapPublicKey []byte
}

// leaderEligible returns the leader-eligible nodes of s, in store order: each
// node whose record records.CheckReplicator accepts. An error from
// CheckReplicator other than ErrNotReplicator is returned.
func leaderEligible(s *store.Store) ([]eligibleNode, error) {
	nodes, err := records.Nodes(s)
	if err != nil {
		return nil, err
	}
	var eligible []eligibleNode
	for _, n := range nodes {
		// records.Nodes checked that the id is a UUID in canonical form.
		id := uuid.MustParse(n.GetId())
		switch err := records.CheckReplicator(s, id); {
		case err == nil:
			eligible = append(eligible, eligibleNode{id: id, wrapPublicKey: n.GetWrapPublicKey()})
		case !errors.Is(err, records.ErrNotReplicator):
			return nil, err
		}
	}
	return eligible, nil
}

// wrapMissing is step 1 of Run: it writes a wrap of dk for each of eligible
// that wraps, the live key wraps, hold none of dk for.
func (h *Housekeeper) wrapMissing(ctx context.Context, dk DataKey, eligible []eligibleNode, wraps []*pb.KeyWrapRecord) error {
	present := map[uuid.UUID]bool{}
	for _, w := range wraps {
		if w.GetDataKeyId() == dk.ID {
			// records.KeyWraps checked that the node ID is a UUID.
			present[uuid.MustParse(w.GetNodeId())] = true
		}
	}
	for _, n := range eligible {
		if present[n.id] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		k, value, err := WrapRecord(dk, h.Cluster, n.id, n.wrapPublicKey)
		if err != nil {
			return err
		}
		if err := h.Write(k, value, false); err != nil {
			return fmt.Errorf("secrets: write the wrap of data key %s for node %s: %w", dk.ID, n.id, err)
		}
	}
	return nil
}

// deleteOthers is step 2 of Run: it deletes each of wraps, the live key
// wraps, whose node is not one of eligible.
func (h *Housekeeper) deleteOthers(ctx context.Context, eligible []eligibleNode, wraps []*pb.KeyWrapRecord) error {
	isEligible := make(map[uuid.UUID]bool, len(eligible))
	for _, n := range eligible {
		isEligible[n.id] = true
	}
	for _, w := range wraps {
		// records.KeyWraps checked that the node ID is a UUID.
		node := uuid.MustParse(w.GetNodeId())
		if isEligible[node] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := h.Delete(store.Key{Kind: store.KindKeyWrap, ID: records.KeyWrapID(w.GetDataKeyId(), node)}); err != nil {
			return fmt.Errorf("secrets: delete the wrap of data key %s for node %s: %w", w.GetDataKeyId(), node, err)
		}
	}
	return nil
}
