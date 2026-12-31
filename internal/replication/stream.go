package replication

import (
	"context"
	"errors"
	"fmt"
	"io"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// Follow keeps this node's store, s with clock c, in step with the store of
// node leader, which client calls (spec section 13, "Live stream"). It checks
// that leader may replicate (records.CheckReplicator), sends this node's
// digest, and applies the catch-up batch the leader answers with; then it
// applies each record the leader sends, until the stream ends or ctx is done.
// Each message is a batch applied whole or not at all (store.ApplyBatch).
// Before applying each one it checks leader again, so a follower stops by
// itself once its own store says its leader was removed or made a worker:
// the error then satisfies errors.Is(err, records.ErrNotReplicator), and
// nothing more is applied. Follow names leader on its call
// (transport.WithPeer), so the node the transport verifies is the node the
// check approved.
//
// Follow returns nil only when ctx is done. Every other ending is an error:
// the leader's, which carries its code (FailedPrecondition once it no longer
// leads, PermissionDenied once this node may no longer replicate, Unavailable
// when its store closed), or one of this node's own. A record stamped more
// than hlc.MaxDrift ahead of c ends Follow with an error that satisfies
// errors.Is(err, hlc.ErrFuture); the records applied before it stay, since
// each was valid when it arrived.
func Follow(ctx context.Context, s *store.Store, c *hlc.Clock, leader uuid.UUID, client pbconnect.PeerServiceClient) error {
	err := follow(transport.WithPeer(ctx, leader), s, c, leader, client)
	if ctx.Err() != nil {
		return nil // Follow was asked to stop
	}
	return fmt.Errorf("replication: follow node %s: %w", leader, err)
}

// follow runs Follow until the stream ends. It always returns an error.
func follow(ctx context.Context, s *store.Store, c *hlc.Clock, leader uuid.UUID, client pbconnect.PeerServiceClient) error {
	if err := records.CheckReplicator(s, leader); err != nil {
		return err
	}
	digest, err := sendableDigest(s)
	if err != nil {
		return fmt.Errorf("read this node's digest: %w", err)
	}
	stream, err := client.Replicate(ctx, &pb.ReplicateRequest{Digest: encodeDigest(digest)})
	if err != nil {
		return err
	}
	err = applyStream(s, c, leader, stream)
	if closeErr := stream.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("close the stream: %w", closeErr))
	}
	return err
}

// applyStream applies each batch that stream from leader carries, until
// receiving, checking or applying one fails. It always returns an error.
func applyStream(s *store.Store, c *hlc.Clock, leader uuid.UUID, stream pbconnect.PeerServiceReplicateClientStream) error {
	for {
		res, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return errors.New("the leader ended the stream without saying why")
		}
		if err != nil {
			return err
		}
		recs, err := decodeRecords(res.GetRecords())
		if err != nil {
			return fmt.Errorf("the leader's records: %w", err)
		}
		if err := records.CheckReplicator(s, leader); err != nil {
			return err
		}
		if err := s.ApplyBatch(c, recs); err != nil {
			return fmt.Errorf("the leader's records: %w", err)
		}
	}
}

// Replicate streams this node's records to a follower, while this node leads.
// In order, it checks that this node leads, subscribes to the store, and sends
// as one batch every record it holds that wins against the follower's digest;
// then it sends each record the store announces, one per message. So a record
// stored at any moment reaches the follower, perhaps twice, which the merge
// rule makes harmless.
//
// Before each message it checks again that this node leads and that the
// caller may replicate, since a stream outlives the checks that opened it.
// Every ending carries a code: FailedPrecondition once this node no longer
// leads, or once the caller's build is below the cluster's data level,
// PermissionDenied once the caller may no longer replicate, Unavailable when
// the store closes, and the context's error when the caller goes away.
func (sv *Server) Replicate(ctx context.Context, req *pb.ReplicateRequest, stream pbconnect.PeerServiceReplicateServerStream) error {
	caller, err := sv.caller(ctx)
	if err != nil {
		return err
	}
	theirs, err := decodeDigest(req.GetDigest())
	if err != nil {
		return connectError(connect.CodeInvalidArgument, fmt.Errorf("replication: replicate: %w", err))
	}
	if err := sv.checkLeading(); err != nil {
		return err
	}
	stored, cancel := sv.store.Subscribe()
	defer cancel()
	sv.betweenSubscribeAndCatchUp() // after Subscribe, before NewerThan: see its doc
	catchUp, err := sendableNewerThan(sv.store, theirs)
	if err != nil {
		return storeError(fmt.Errorf("replication: replicate: find the records the caller lacks: %w", err))
	}
	if err := sv.send(caller, stream, catchUp); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case r, ok := <-stored:
			if !ok {
				return connect.NewError(connect.CodeUnavailable, "replication: replicate: the responding node's store closed")
			}
			recs, err := sendable(sv.store, []store.Record{r}, recordKind)
			if err != nil {
				return storeError(fmt.Errorf("replication: replicate: %w", err))
			}
			if len(recs) == 0 {
				continue
			}
			if err := sv.send(caller, stream, recs); err != nil {
				return err
			}
		}
	}
}

// send sends recs to caller as one batch, if this node still leads and caller
// may still replicate.
func (sv *Server) send(caller uuid.UUID, stream pbconnect.PeerServiceReplicateServerStream, recs []store.Record) error {
	if err := sv.checkLeading(); err != nil {
		return err
	}
	if err := sv.checkCaller(caller); err != nil {
		return err
	}
	return stream.Send(&pb.ReplicateResponse{Records: encodeRecords(recs)})
}

// checkLeading returns FailedPrecondition unless this node leads.
func (sv *Server) checkLeading() error {
	if !sv.isLeader() {
		return connect.NewError(connect.CodeFailedPrecondition, "replication: replicate: the responding node is not the leader")
	}
	return nil
}
