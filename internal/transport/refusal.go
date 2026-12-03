package transport

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/szatmary/homestead/internal/ca"
)

// RefusalHeader is the response header in which RequireNode names why it
// refused a call, so the calling node can act on the reason without parsing
// the message in the body.
const RefusalHeader = "Homestead-Refusal"

// The errors Refusal reports for the refusals a node acts on.
var (
	// ErrRemoved means a peer refused this node because it is not an
	// approved member: it has been removed from the cluster.
	ErrRemoved = errors.New("transport: a peer refused this node: it is not an approved member")
	// ErrKeyMismatch means a peer refused this node because its
	// certificate's public key is not the one recorded for it.
	ErrKeyMismatch = errors.New("transport: a peer refused this node: its certificate key is not the one recorded for it")
	// ErrExpired means a peer refused this node's call because its
	// certificate has expired; only the renewal call accepts it.
	ErrExpired = errors.New("transport: a peer refused this node: its certificate has expired")
)

// refusal ties a reason RequireNode gives to the peer-check error it stands
// for and to the error Refusal reports for it.
type refusal struct {
	reason string
	cause  error // from the peer checks
	err    error // reported by Refusal
}

var refusals = []refusal{
	{"removed", ca.ErrRemoved, ErrRemoved},
	{"key-mismatch", ca.ErrKeyMismatch, ErrKeyMismatch},
	{"expired", ca.ErrExpired, ErrExpired},
}

// The reasons RequireNode gives for refusals a node cannot act on.
const (
	// reasonNotNodeConnection means the call did not arrive on a node
	// connection.
	reasonNotNodeConnection = "not-node-connection"
	// reasonInvalidCertificate means the certificate failed the checks
	// against the cluster CA, for instance because the CA has expired.
	reasonInvalidCertificate = "invalid-certificate"
)

// refusalReason is the reason RequireNode gives for a peer-check error.
func refusalReason(err error) string {
	for _, r := range refusals {
		if errors.Is(err, r.cause) {
			return r.reason
		}
	}
	return reasonInvalidCertificate
}

// refuse answers a call that RequireNode refuses: 403 Forbidden, the reason
// in RefusalHeader, and the message in the body.
func refuse(w http.ResponseWriter, reason, message string) {
	w.Header().Set(RefusalHeader, reason)
	http.Error(w, "transport: node-only call refused: "+message, http.StatusForbidden)
}

// Refusal returns nil unless resp is RequireNode's refusal of a call. Then it
// returns ErrRemoved, ErrKeyMismatch, or ErrExpired when the refusal was for
// that reason, and otherwise an error that names the reason. It neither reads
// nor closes the body.
//
// Only a refusal received over a NodeClient connection says anything about
// this node: that client checked the peer as a member before sending.
func Refusal(resp *http.Response) error {
	reason := resp.Header.Get(RefusalHeader)
	if reason == "" {
		return nil
	}
	for _, r := range refusals {
		if reason == r.reason {
			return r.err
		}
	}
	return fmt.Errorf("transport: a peer refused this node's call, giving the reason %q", reason)
}
