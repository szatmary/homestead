package cli

import (
	"errors"
	"slices"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// How a command reads the error of a call it made, to the daemon or to the
// cluster: by whether the server answered, and then by the Connect code, and
// its detail where one code has two meanings (notMoved); never by the
// message's text, which the user is shown as it came.

// answer returns the server's answer that err, from a call, is; false when
// err is a failure to reach the server, or to hear its answer.
func answer(err error) (*connect.Error, bool) {
	cerr, ok := errors.AsType[*connect.Error](err)
	if !ok || !cerr.IsRemote() {
		return nil, false
	}
	return cerr, true
}

// notMoved reports whether a, an Aborted answer, refuses a removal as the
// node's containers with Cluster folders didn't move off it first: it carries a
// NotMoved detail (public.proto), which a hand-off that timed out doesn't. Its
// message is then the refusal's few words, as "web didn't move".
func notMoved(a *connect.Error) bool {
	return slices.ContainsFunc(a.Details(), func(d *connect.ErrorDetail) bool {
		msg, err := connectproto.UnmarshalErrorDetail(d)
		_, ok := msg.(*pb.NotMoved)
		return err == nil && ok
	})
}
