package storage

import (
	"errors"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// notSentDetail is the full name of ShareCallNotSent, the type of its error
// detail.
var notSentDetail = string((&pb.ShareCallNotSent{}).ProtoReflect().Descriptor().FullName())

// CallNotSent is the answer to a share's call that didn't run, for err:
// Unavailable, with a ShareCallNotSent. The node had no connection to pass
// it on to its services over, or the server is stopping.
func CallNotSent(err error) *connect.Error {
	answer := connect.NewError(connect.CodeUnavailable, err.Error())
	detail, detailErr := connectproto.NewErrorDetail(&pb.ShareCallNotSent{})
	if detailErr != nil {
		return answer.WithCause(errors.Join(err, detailErr))
	}
	return answer.WithCause(err).WithDetail(detail)
}

// IsCallNotSent reports whether err, of a share's call, is its node's
// CallNotSent.
func IsCallNotSent(err error) bool {
	e, ok := errors.AsType[*connect.Error](err)
	if !ok || !e.IsRemote() || e.Code() != connect.CodeUnavailable {
		return false
	}
	for _, d := range e.Details() {
		if d.Type == notSentDetail {
			return true
		}
	}
	return false
}
