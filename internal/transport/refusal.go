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

// The errors a NodeClient call fails with when RequireNode refuses it, by the
// reason it gives.
var (
	// ErrRemoved means a peer refused this node because the peer's member
	// list records it as removed: it has been removed from the cluster.
	ErrRemoved = errors.New("transport: a peer refused this node: the peer's member list records it as removed")
	// ErrNotMember means a peer refused this node because the peer's member
	// list has no approved or removed record of it. A node takes no action
	// on it: the refusing peer may simply be behind, such as a worker whose
	// copy of the list predates this node's approval, or a node that has
	// wiped its store. Removed records are never deleted, so a peer that
	// knows of a removal refuses with ErrRemoved.
	ErrNotMember = errors.New("transport: a peer refused this node: the peer's member list has no approved or removed record of it")
	// ErrKeyMismatch means a peer refused this node because its
	// certificate's public key is not the one recorded for it.
	ErrKeyMismatch = errors.New("transport: a peer refused this node: its certificate key is not the one recorded for it")
	// ErrExpired means a peer refused this node's call because its
	// certificate has expired; only the renewal call accepts it.
	ErrExpired = errors.New("transport: a peer refused this node: its certificate has expired")
)

// refusal ties a reason RequireNode gives to the peer-check error it stands
// for and to the error refusalError reports for it.
type refusal struct {
	reason string
	cause  error // from the peer checks
	err    error // reported by refusalError
}

var refusals = []refusal{
	{"removed", ca.ErrRemoved, ErrRemoved},
	{"not-member", ca.ErrNotMember, ErrNotMember},
	{"key-mismatch", ca.ErrKeyMismatch, ErrKeyMismatch},
	{"expired", ca.ErrExpired, ErrExpired},
}

// The reasons RequireNode gives that have no error of their own: refusalError
// reports them as an error that names the reason.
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

// refusalError returns nil unless resp is RequireNode's refusal of a call.
// Then it returns ErrRemoved, ErrNotMember, ErrKeyMismatch, or ErrExpired when
// the refusal was for that reason, and otherwise an error that names the
// reason. It neither reads nor closes the body.
//
// The header proves nothing by itself: any server can send it. A node acts on
// a refusal only as NodeClient reports it, which is after the certificate of
// the server that sent this response has passed every peer check and named
// the node the call was meant for. So the refusal comes from a node that this
// node's member list approves, at the moment the response arrived.
func refusalError(resp *http.Response) error {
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
