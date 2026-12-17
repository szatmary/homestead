package services

import (
	"context"
	"crypto/subtle"
	"errors"

	"connectrpc.com/connect/v2"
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
