package replication

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/store"
)

// MergeWith merges this node's store, s with clock c, with peer's (spec
// section 13, "Merge on connect"):
//  1. It sends this node's digest.
//  2. It applies the records peer holds that win against it.
//  3. It pushes to peer the records this node holds that win against peer's
//     digest, if there are any.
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
func MergeWith(ctx context.Context, s *store.Store, c *hlc.Clock, peer pbconnect.PeerServiceClient) error {
	digest, err := s.Digest()
	if err != nil {
		return fmt.Errorf("replication: merge: read this node's digest: %w", err)
	}
	res, err := peer.Merge(ctx, &pb.MergeRequest{Digest: encodeDigest(digest)})
	if err != nil {
		return fmt.Errorf("replication: merge: %w", err)
	}
	theirs, err := decodeRecords(res.GetRecords())
	if err != nil {
		return fmt.Errorf("replication: merge: the peer's records: %w", err)
	}
	theirDigest, err := decodeDigest(res.GetDigest())
	if err != nil {
		return fmt.Errorf("replication: merge: the peer's digest: %w", err)
	}
	if err := applyBatch(s, c, theirs); err != nil {
		return fmt.Errorf("replication: merge: the peer's records: %w", err)
	}

	ours, err := s.NewerThan(theirDigest)
	if err != nil {
		return fmt.Errorf("replication: merge: find the records the peer lacks: %w", err)
	}
	if len(ours) == 0 {
		return nil
	}
	if _, err := peer.PushRecords(ctx, &pb.PushRecordsRequest{Records: encodeRecords(ours)}); err != nil {
		if connect.CodeOf(err) == connect.CodeFailedPrecondition {
			return fmt.Errorf("replication: merge: the peer refused this node's records as too far ahead of its clock: %w", err)
		}
		return fmt.Errorf("replication: merge: push records: %w", err)
	}
	return nil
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
	ours, err := sv.store.Digest()
	if err != nil {
		return nil, connectError(connect.CodeInternal, fmt.Errorf("replication: merge: read the responding node's digest: %w", err))
	}
	newer, err := sv.store.NewerThan(theirs)
	if err != nil {
		return nil, connectError(connect.CodeInternal, fmt.Errorf("replication: merge: find the records the caller lacks: %w", err))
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
	if err := applyBatch(sv.store, sv.clock, recs); err != nil {
		err = fmt.Errorf("replication: push records from node %s: %w", caller, err)
		if errors.Is(err, hlc.ErrFuture) {
			sv.markSkewed(caller)
			return nil, connectError(connect.CodeFailedPrecondition, err)
		}
		return nil, connectError(connect.CodeInternal, err)
	}
	return &pb.PushRecordsResponse{}, nil
}

// applyBatch applies recs to s by the merge rule, all or none: if any is
// stamped more than hlc.MaxDrift ahead of c, it applies none, leaves c as it
// was, and returns an error naming that record that satisfies
// errors.Is(err, hlc.ErrFuture). It observes the latest stamp first: that
// stamp is the furthest ahead, so if c accepts it, c accepts every stamp of
// the batch.
func applyBatch(s *store.Store, c *hlc.Clock, recs []store.Record) error {
	if len(recs) == 0 {
		return nil
	}
	latest := slices.MaxFunc(recs, func(a, b store.Record) int { return a.Stamp.Compare(b.Stamp) })
	if err := c.Observe(latest.Stamp); err != nil {
		return fmt.Errorf("%s: %w", describe(latest.Key), err)
	}
	for _, r := range recs {
		if _, err := s.Apply(c, r); err != nil {
			return err
		}
	}
	return nil
}
