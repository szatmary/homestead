package cli

import (
	"errors"

	"connectrpc.com/connect/v2"
)

// How a command reads the error of a call it made, to the daemon or to the
// cluster: by whether the server answered, and then by the Connect code, never
// by the message's text, which the user is shown as it came.

// answer returns the server's answer that err, from a call, is; false when
// err is a failure to reach the server, or to hear its answer.
func answer(err error) (*connect.Error, bool) {
	cerr, ok := errors.AsType[*connect.Error](err)
	if !ok || !cerr.IsRemote() {
		return nil, false
	}
	return cerr, true
}
