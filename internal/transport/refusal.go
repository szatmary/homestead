package transport

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/quic-go/quic-go"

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
	return fmt.Errorf("%w, giving the reason %q", errRefusedForAnotherReason, reason)
}

// errRefusedForAnotherReason is a refusal by RequireNode for a reason with
// no error of its own.
var errRefusedForAnotherReason = errors.New("transport: a peer refused this node's call")

// errServerFailsChecks means a node call was answered by a server whose
// certificate fails this node's peer checks now.
var errServerFailsChecks = errors.New("transport: the server's certificate fails the peer checks")

// Refusal is how a node call was refused, as RefusalOf tells.
type Refusal int

const (
	// NotRefused means the call wasn't refused: it failed some other way,
	// as a call to a node that can't be reached does.
	NotRefused Refusal = iota
	// RefusedByPeer means the node called refused this node: RequireNode
	// refused the call (ErrRemoved, ErrNotMember, ErrKeyMismatch, ErrExpired
	// or another reason), or the handshake refused its certificate.
	RefusedByPeer
	// RefusedPeer means this node refused the server that answered: its
	// certificate failed the peer checks, at the handshake or on the
	// response, or it named another node (ErrUnexpectedPeer).
	RefusedPeer
)

// RefusalOf returns how a NodeClient or NodeH3Client call that failed with
// err was refused, if it was.
func RefusalOf(err error) Refusal {
	for _, r := range refusals {
		if errors.Is(err, r.err) {
			return RefusedByPeer
		}
	}
	for _, r := range refusals {
		// A peer check's own error: this node's check of the server failed.
		if errors.Is(err, r.cause) {
			return RefusedPeer
		}
	}
	switch {
	case errors.Is(err, errRefusedForAnotherReason):
		return RefusedByPeer
	case errors.Is(err, errServerFailsChecks), errors.Is(err, ErrUnexpectedPeer):
		return RefusedPeer
	}
	if e, ok := errors.AsType[*quic.TransportError](err); ok && e.ErrorCode.IsCryptoError() {
		if e.Remote {
			return RefusedByPeer
		}
		return RefusedPeer
	}
	return NotRefused
}
