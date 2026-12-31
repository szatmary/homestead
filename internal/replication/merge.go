package replication

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// MergeWith merges this node's store, s with clock c, with the store of node
// peer, which client calls (spec section 13, "Merge on connect"):
//  1. It checks that peer may replicate (records.CheckReplicator), and sends
//     this node's digest.
//  2. It checks again, and applies the records peer holds that win against
//     that digest, whole or not at all (store.ApplyBatch).
//  3. If this node holds records that win against peer's digest, it checks
//     again, and pushes them to peer.
//
// A failed check is an error that satisfies errors.Is(err,
// records.ErrNotReplicator), and nothing more is applied or sent. This node's
// own store decides: a node whose store does not yet hold peer's record cannot
// merge with it. MergeWith names peer on each call (transport.WithPeer), so
// the node the transport verifies is the node the check approved.
//
// Neither side sends a record, or names one in its digest, whose kind needs a
// data level above the cluster's (sendable).
//
// After it succeeds both stores hold the same records, unless either was
// written to meanwhile. A crash midway leaves a partial merge, which the next
// merge completes.
//
// If a record from peer is stamped more than hlc.MaxDrift ahead of c, no
// record is applied and the error satisfies errors.Is(err, hlc.ErrFuture):
// peer is skewed. If peer refuses this node's records as stamped too far
// ahead of its own clock, the error says so; this node's own clock is then
// the one ahead, which hlc.Clock.AheadOfWall reports.
func MergeWith(ctx context.Context, s *store.Store, c *hlc.Clock, peer uuid.UUID, client pbconnect.PeerServiceClient) error {
	if err := mergeWith(transport.WithPeer(ctx, peer), s, c, peer, client); err != nil {
		return fmt.Errorf("replication: merge with node %s: %w", peer, err)
	}
	return nil
}

func mergeWith(ctx context.Context, s *store.Store, c *hlc.Clock, peer uuid.UUID, client pbconnect.PeerServiceClient) error {
	if err := records.CheckReplicator(s, peer); err != nil {
		return err
	}
	digest, err := sendableDigest(s)
	if err != nil {
		return fmt.Errorf("read this node's digest: %w", err)
	}
	res, err := client.Merge(ctx, &pb.MergeRequest{Digest: encodeDigest(digest)})
	if err != nil {
		return err
	}
	theirs, err := decodeRecords(res.GetRecords())
	if err != nil {
		return fmt.Errorf("the peer's records: %w", err)
	}
	theirDigest, err := decodeDigest(res.GetDigest())
	if err != nil {
		return fmt.Errorf("the peer's digest: %w", err)
	}
	if err := records.CheckReplicator(s, peer); err != nil {
		return err
	}
	if err := s.ApplyBatch(c, theirs); err != nil {
		return fmt.Errorf("the peer's records: %w", err)
	}

	ours, err := sendableNewerThan(s, theirDigest)
	if err != nil {
		return fmt.Errorf("find the records the peer lacks: %w", err)
	}
	if len(ours) == 0 {
		return nil
	}
	if err := records.CheckReplicator(s, peer); err != nil {
		return err
	}
	if _, err := client.PushRecords(ctx, &pb.PushRecordsRequest{Records: encodeRecords(ours)}); err != nil {
		if connect.CodeOf(err) == connect.CodeFailedPrecondition {
			return fmt.Errorf("the peer refused this node's records as too far ahead of its clock: %w", err)
		}
		return fmt.Errorf("push records: %w", err)
	}
	return nil
}

// Fetch returns every record that node peer holds, which client calls,
// deletion markers included: what Merge answers a node that holds nothing.
// It is the copy that a node whose clock ran ahead takes in place of its
// own store (spec section 12, "A clock that was ahead"). It first checks, in
// s, the store this node holds now, that peer may replicate
// (records.CheckReplicator): a failed check is an error that satisfies
// errors.Is(err, records.ErrNotReplicator), and nothing is called. It
// changes neither store, and names peer on its call (transport.WithPeer).
func Fetch(ctx context.Context, s *store.Store, peer uuid.UUID, client pbconnect.PeerServiceClient) ([]store.Record, error) {
	if err := records.CheckReplicator(s, peer); err != nil {
		return nil, fmt.Errorf("replication: fetch the records of node %s: %w", peer, err)
	}
	res, err := client.Merge(transport.WithPeer(ctx, peer), &pb.MergeRequest{})
	if err != nil {
		return nil, fmt.Errorf("replication: fetch the records of node %s: %w", peer, err)
	}
	recs, err := decodeRecords(res.GetRecords())
	if err != nil {
		return nil, fmt.Errorf("replication: fetch the records of node %s: the peer's records: %w", peer, err)
	}
	return recs, nil
}

// Merge answers MergeWith's first call: the records this node holds that win
// against the caller's digest, and this node's own digest.
func (sv *Server) Merge(ctx context.Context, req *pb.MergeRequest) (*pb.MergeResponse, error) {
	if _, err := sv.caller(ctx); err != nil {
		return nil, err
	}
	theirs, err := decodeDigest(req.GetDigest())
	if err != nil {
		return nil, connectError(connect.CodeInvalidArgument, fmt.Errorf("replication: merge: %w", err))
	}
	ours, err := sendableDigest(sv.store)
	if err != nil {
		return nil, storeError(fmt.Errorf("replication: merge: read the responding node's digest: %w", err))
	}
	newer, err := sendableNewerThan(sv.store, theirs)
	if err != nil {
		return nil, storeError(fmt.Errorf("replication: merge: find the records the caller lacks: %w", err))
	}
	return &pb.MergeResponse{Records: encodeRecords(newer), Digest: encodeDigest(ours)}, nil
}

// PushRecords applies the records that MergeWith pushes, all or none. A
// malformed record refuses them with InvalidArgument. A record stamped more
// than hlc.MaxDrift ahead of this node's clock refuses them with
// FailedPrecondition, naming the record, and marks the caller skewed.
func (sv *Server) PushRecords(ctx context.Context, req *pb.PushRecordsRequest) (*pb.PushRecordsResponse, error) {
	caller, err := sv.caller(ctx)
	if err != nil {
		return nil, err
	}
	recs, err := decodeRecords(req.GetRecords())
	if err != nil {
		return nil, connectError(connect.CodeInvalidArgument, fmt.Errorf("replication: push records: %w", err))
	}
	if err := sv.store.ApplyBatch(sv.clock, recs); err != nil {
		err = fmt.Errorf("replication: push records from node %s: %w", caller, err)
		if errors.Is(err, hlc.ErrFuture) {
			sv.markSkewed(caller)
			return nil, connectError(connect.CodeFailedPrecondition, err)
		}
		return nil, storeError(err)
	}
	return &pb.PushRecordsResponse{}, nil
}
