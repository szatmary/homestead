package services

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"

	"connectrpc.com/connect/v2"

	"github.com/szatmary/homestead/internal/transport"
)

// TokenHeader is the header every call to the services carries the token
// in: the one the daemon made, and handed the container in
// HOMESTEAD_SERVICES_TOKEN.
const TokenHeader = "Homestead-Services-Token"

// requireToken refuses every call that does not carry token in TokenHeader,
// as Unauthenticated: the services' port answers every account on the
// machine, and only the daemon holds the token.
func requireToken(token string) connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			info, ok := connect.CallInfoForServerContext(ctx)
			if !ok {
				return errors.New("services: the call has no call information to read its token from")
			}
			sent := info.RequestHeader().Get(TokenHeader)
			if subtle.ConstantTimeCompare([]byte(sent), []byte(token)) != 1 {
				return connect.NewError(connect.CodeUnauthenticated, "services: the call carries no token, or the wrong one")
			}
			return next(ctx, spec, stream)
		}
	}
}

// PortClient returns the client of the services' port that their daemon
// calls them with: over HTTP/2 with no TLS (h2c), as their streams need, on
// the machine's loopback alone, dialing through d, sending token with
// every call.
func PortClient(token string, d transport.Dialer) *http.Client {
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	return &http.Client{Transport: withToken{token: token, next: &http.Transport{Protocols: &protocols, DialContext: d.DialContext}}}
}

// withToken is a RoundTripper that sends token with each call, in
// TokenHeader, through next.
type withToken struct {
	token string
	next  http.RoundTripper
}

func (t withToken) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set(TokenHeader, t.token)
	return t.next.RoundTrip(req)
}
