package replication

import (
	"slices"

	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// levelOf is the data level that a kind needs, records.LevelOf. A test
// replaces it, to give a kind a level.
var levelOf = records.LevelOf

// sendable returns those of items, taken from s, that may go to a peer: the
// ones whose kind, as kindOf gives it, needs no data level above the
// cluster's. A peer may not know the others yet, and one whose digest or
// batch names a kind it doesn't know refuses the whole. No write makes such a
// record before the cluster is at its level (daemon.Core), so this keeps back
// what came from anywhere else.
func sendable[T any](s *store.Store, items []T, kindOf func(T) store.Kind) ([]T, error) {
	need := func(item T) uint32 { return levelOf(kindOf(item)) }
	if !slices.ContainsFunc(items, func(item T) bool { return need(item) > 0 }) {
		return items, nil
	}
	level, err := records.ClusterLevel(s)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(items), func(item T) bool { return need(item) > level }), nil
}

func recordKind(r store.Record) store.Kind { return r.Key.Kind }

// sendableDigest returns the digest of s that a peer is sent.
func sendableDigest(s *store.Store) ([]store.DigestEntry, error) {
	digest, err := s.Digest()
	if err != nil {
		return nil, err
	}
	return sendable(s, digest, func(e store.DigestEntry) store.Kind { return e.Key.Kind })
}

// sendableNewerThan returns the records of s that a peer whose digest is
// remote is sent: those that win against it.
func sendableNewerThan(s *store.Store, remote []store.DigestEntry) ([]store.Record, error) {
	newer, err := s.NewerThan(remote)
	if err != nil {
		return nil, err
	}
	return sendable(s, newer, recordKind)
}
