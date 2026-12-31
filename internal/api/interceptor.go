package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"connectrpc.com/connect/v2"

	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/records"
)

// newInterceptor lets a call through only if its caller has the access the
// call's policy states (authorize).
func newInterceptor(a *auth.Service) connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			caller, err := admit(ctx, a, spec.Procedure)
			if err != nil {
				return err
			}
			return next(context.WithValue(ctx, mayWriteKey{}, AccessWrite.allows(caller)), spec, stream)
		}
	}
}

// mayWriteKey is the context key of whether a call's caller has AccessWrite.
type mayWriteKey struct{}

// mayWrite reports whether the caller of the call whose context ctx is, which
// newInterceptor let through, may make calls that need AccessWrite too.
func mayWrite(ctx context.Context) bool {
	may, _ := ctx.Value(mayWriteKey{}).(bool)
	return may
}

// everyone is who makes a call that no credential is asked for: every access
// is theirs.
var everyone = auth.Principal{Session: true}

// authorize returns nil if admit lets the caller make the call.
func authorize(ctx context.Context, a *auth.Service, procedure string) error {
	_, err := admit(ctx, a, procedure)
	return err
}

// admit returns the caller of the call whose context ctx is if it has
// the access that procedure's policy states (Policies): anyone has
// AccessNone, and every access while no admin password is set, as the
// cluster is open then; a call the cluster makes of itself in this process
// (isClusterCall), whatever its access; any other access, only the caller the
// call's cookie or token proves, whom a authenticates now, and whose session
// or scope allows it.
// A call that MakesToken, while the cluster is open, is
// FailedPrecondition. A call with no valid credential is Unauthenticated,
// and one whose caller the access does not allow, PermissionDenied. A
// procedure with no policy, or one whose access is unset, is refused, as
// Internal: the policy is missing.
func admit(ctx context.Context, a *auth.Service, procedure string) (auth.Principal, error) {
	policy, ok := Policies[procedure]
	switch {
	case !ok || policy.Access == 0:
		return auth.Principal{}, fmt.Errorf("api: %s has no access policy, so no caller may call it", procedure)
	case policy.Access == AccessNone:
		return auth.Principal{}, nil
	case isClusterCall(ctx):
		// A call the cluster makes of itself in this process (the job runner),
		// which no network request can be: it runs as the cluster, with every
		// access. The job runner calls only allow-listed procedures, and never
		// one that MakesToken.
		return everyone, nil
	}
	set, err := a.PasswordSet()
	if err != nil {
		return auth.Principal{}, err
	}
	switch {
	case !set && policy.MakesToken:
		return auth.Principal{}, connect.NewError(connect.CodeFailedPrecondition, "api: no token or SSH key is added while the cluster is open: while no admin password is set, every call is allowed with no credential, so set a password first")
	case !set:
		return everyone, nil
	}
	h, err := credentials(ctx)
	if err != nil {
		return auth.Principal{}, err
	}
	caller, err := a.Authenticate(h)
	if err != nil {
		return auth.Principal{}, err
	}
	if !policy.Access.allows(caller) {
		return auth.Principal{}, connect.Errorf(connect.CodePermissionDenied, "api: %s needs %s access, which the caller's credential does not allow", procedure, policy.Access)
	}
	return caller, nil
}

// credentials returns the headers of the call whose context ctx is that
// carry its credentials, as auth.Service.Authenticate reads them: the
// cookies, and Authorization.
func credentials(ctx context.Context) (http.Header, error) {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return nil, errors.New("api: the call has no call information to read its credentials from")
	}
	h := http.Header{}
	for _, key := range []string{"Cookie", "Authorization"} {
		for _, v := range info.RequestHeader().Values(key) {
			h.Add(key, v)
		}
	}
	return h, nil
}

// internalError is the message of every error that tells the caller nothing
// but that the node failed: the node logs what it was.
const internalError = "internal error"

// codes are the errors that the API answers with a code of their own, each
// with the error's message; every other error is Internal (errorCodes).
func codes(errs Errors) []struct {
	err  error
	code connect.Code
} {
	return []struct {
		err  error
		code connect.Code
	}{
		{auth.ErrUnauthenticated, connect.CodeUnauthenticated},
		{auth.ErrRateLimited, connect.CodeResourceExhausted},
		{auth.ErrSetupNeeded, connect.CodeFailedPrecondition},
		{auth.ErrSetupDone, connect.CodeFailedPrecondition},
		{auth.ErrPasswordSet, connect.CodeFailedPrecondition},
		{auth.ErrPasswordLength, connect.CodeInvalidArgument},
		{auth.ErrUnknownToken, connect.CodeNotFound},
		{records.ErrInvalidName, connect.CodeInvalidArgument},
		{records.ErrSecretSize, connect.CodeInvalidArgument},
		{join.ErrNotPending, connect.CodeNotFound},
		{join.ErrInvalidPriority, connect.CodeInvalidArgument},
		{join.ErrNeedsPodman, connect.CodeFailedPrecondition},
		{errs.NoLeader, connect.CodeUnavailable},
		{errs.NotLeader, connect.CodeUnavailable},
		{errs.InvalidChange, connect.CodeInvalidArgument},
		{errs.NotApproved, connect.CodeNotFound},
		{errs.LastEligible, connect.CodeFailedPrecondition},
		{errs.HandoffTimeout, connect.CodeAborted},
	}
}

// wrongSecret is the message of a wrong password or setup code, which does
// not say which was wrong.
const wrongSecret = "api: the password or code is wrong"

// errorCodes gives every error a call returns its Connect code (public.proto,
// "Errors"):
//   - a *connect.Error, which a handler or newInterceptor chose, as it is;
//   - a wrong password or setup code, PermissionDenied, saying no more;
//   - a removal whose containers with Cluster folders didn't move off the node first, as
//     join.NotMovedError answers it: Aborted, with a NotMoved detail, and
//     its few words;
//   - what needs a data level the cluster is not at, FailedPrecondition, with
//     the few words of the *records.LevelError alone;
//   - an error of codes, its code, with its message;
//   - any other, Internal, saying only "internal error": the node logs the
//     error, with the call's procedure, and the caller is told nothing of
//     the node's inner workings.
func errorCodes(errs Errors, log *slog.Logger) connect.ServerInterceptor {
	coded := codes(errs)
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			err := next(ctx, spec, stream)
			if err == nil {
				return nil
			}
			if cerr, ok := errors.AsType[*connect.Error](err); ok {
				return cerr
			}
			if errors.Is(err, auth.ErrBadPassword) || errors.Is(err, auth.ErrBadCode) {
				return connect.NewError(connect.CodePermissionDenied, wrongSecret).WithCause(err)
			}
			if nm, ok := errors.AsType[*join.NotMovedError](err); ok {
				return nm.ConnectError()
			}
			if behind, ok := errors.AsType[*records.LevelError](err); ok {
				return connect.NewError(connect.CodeFailedPrecondition, behind.Error()).WithCause(err)
			}
			for _, c := range coded {
				if errors.Is(err, c.err) {
					return connect.NewError(c.code, err.Error()).WithCause(err)
				}
			}
			log.Error("public API call failed", "procedure", spec.Procedure, "err", err)
			return connect.NewError(connect.CodeInternal, internalError).WithCause(err)
		}
	}
}
