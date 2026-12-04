package cli

import (
	"errors"

	"connectrpc.com/connect/v2"
)

// How a command reads the error of a call it made, to the daemon or to the
// cluster: by whether the server answered, and then by the Connect code, never
// by the message's text, which the user is shown as it came.

// answered reports whether err, from a call, is the answer of the server
// called, rather than a failure to reach it.
func answered(err error) bool {
	cerr, ok := errors.AsType[*connect.Error](err)
	return ok && cerr.IsRemote()
}

// message is the message of err, an answer of the server called.
func message(err error) string {
	cerr, _ := errors.AsType[*connect.Error](err)
	return cerr.Message()
}
