package join

import (
	"context"
	"errors"
	"io"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/transport"
)

// A member that does not lead relays each JoinService call to the leader,
// over its node client (Deps.LeaderClient), and keeps no state of its own:
// the joining node calls again, through the same member, after any failure
// that calling again may mend (mendable).
// The leader serves JoinService to its members' node connections, so a call
// a member relays arrives there behind the peer checks. A node that gets a
// relayed call but does not lead, because leadership has moved on, fails it
// with Unavailable, rather than relay it again.

func relayStart(ctx context.Context, d Deps, req *pb.JoinStartRequest) (*pb.JoinStartResponse, error) {
	leader, err := leaderService(ctx, d)
	if err != nil {
		return nil, err
	}
	resp, err := leader.JoinStart(ctx, req)
	if err != nil {
		return nil, relayed(err)
	}
	return resp, nil
}

func relayReveal(ctx context.Context, d Deps, req *pb.JoinRevealRequest) (*pb.JoinRevealResponse, error) {
	leader, err := leaderService(ctx, d)
	if err != nil {
		return nil, err
	}
	resp, err := leader.JoinReveal(ctx, req)
	if err != nil {
		return nil, relayed(err)
	}
	return resp, nil
}

// relayAwait relays the leader's JoinAwait stream to stream, until the
// leader ends it. A leader change ends it with an error, as the leader that
// stops leading ends its stream.
func relayAwait(ctx context.Context, d Deps, req *pb.JoinAwaitRequest, stream pbconnect.JoinServiceJoinAwaitServerStream) error {
	leader, err := leaderService(ctx, d)
	if err != nil {
		return err
	}
	upstream, err := leader.JoinAwait(ctx, req)
	if err != nil {
		return relayed(err)
	}
	err = forward(upstream, stream)
	if closeErr := upstream.Close(); closeErr != nil {
		err = errors.Join(err, connect.NewError(connect.CodeUnavailable, "join: close the stream relayed from the leader: "+closeErr.Error()).WithCause(closeErr))
	}
	return err
}

// forward sends each message of upstream on stream, until upstream ends.
func forward(upstream pbconnect.JoinServiceJoinAwaitClientStream, stream pbconnect.JoinServiceJoinAwaitServerStream) error {
	for {
		msg, err := upstream.Receive()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return relayed(err)
		}
		if err := stream.Send(msg); err != nil {
			return err
		}
	}
}

// leaderService returns a JoinService client aimed at the leader, for a call
// that this node, which does not lead, relays. A call that a member has
// relayed here already, and one made when this node knows of no leader it
// can reach, fail with Unavailable.
func leaderService(ctx context.Context, d Deps) (pbconnect.JoinServiceClient, error) {
	if _, relayedHere := transport.NodeFromContext(ctx); relayedHere {
		return nil, connect.NewError(connect.CodeUnavailable,
			"join: a member relayed this call here, as to the leader, but this node does not lead: call again")
	}
	client, baseURL, ok := d.LeaderClient()
	if !ok {
		return nil, connect.NewError(connect.CodeUnavailable,
			"join: this node does not lead, and knows of no leader it can reach: call again later")
	}
	return pbconnect.NewJoinServiceClient(connect.NewClient(connecthttp.NewTransport(client, baseURL))), nil
}

// relayed returns err, the error of a relayed call, as this node's own, with
// the same message. Connect never passes on another server's error as a
// handler's: it would send Internal, saying nothing. The code is err's, but
// for an error that calling again may mend (mendable), which is Unavailable:
// an error of this node's own client means that the leader gave no answer,
// as when the connection to it is lost, and the joining node must hear that
// calling again may mend it, not take the code, Internal say, for the
// leader's answer.
func relayed(err error) *connect.Error {
	msg := err.Error()
	if ce, ok := errors.AsType[*connect.Error](err); ok {
		msg = ce.Message()
	}
	code := connect.CodeOf(err)
	if mendable(err) {
		code = connect.CodeUnavailable
	}
	return connect.NewError(code, "join: relayed to the leader: "+msg).WithCause(err)
}
