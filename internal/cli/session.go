package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/auth"
)

// session is the admin session in which homestead login makes its token (spec
// §15): a login with the admin password, whose cookie, which the cluster
// sets, authenticates its calls until it ends.
type session struct {
	base   string // the URL of the node it is on
	auth   pbconnect.AuthServiceClient
	tokens pbconnect.TokenServiceClient
}

// openSession logs in to the node at base with password, over client, which
// trusts the cluster CA alone.
func openSession(client *http.Client, base, password string) (*session, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	withCookie := *client
	withCookie.Jar = jar // the session's cookie, from Login to Logout
	conn := connect.NewClient(connecthttp.NewTransport(&withCookie, base))
	s := &session{base: base, auth: pbconnect.NewAuthServiceClient(conn), tokens: pbconnect.NewTokenServiceClient(conn)}
	if _, err := s.auth.Login(context.Background(), &pb.AuthServiceLoginRequest{Password: password}); err != nil {
		return nil, loginError(base, err)
	}
	return s, nil
}

// loginError is the error of a Login call to the node at base that failed,
// as the user is told it.
func loginError(base string, err error) error {
	if a, ok := answer(err); ok {
		switch a.Code() {
		case connect.CodePermissionDenied:
			return errors.New("the password is wrong")
		case connect.CodeFailedPrecondition:
			return errors.New("the cluster has no admin password yet: set one at the web page's setup form, with the setup code that homestead init printed")
		}
	}
	return callError(base, err)
}

// createToken makes a write token named name. When that fails, it ends the
// session, which has nothing more to do.
func (s *session) createToken(name string) (*pb.TokenServiceCreateResponse, error) {
	token, err := s.tokens.Create(context.Background(), &pb.TokenServiceCreateRequest{Name: name, Scope: pb.TokenScope_TOKEN_SCOPE_WRITE})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("make the token: %w", callError(s.base, err)), s.end())
	}
	return token, nil
}

// revoke revokes the token whose id is id, which the session made, and which
// nobody holds.
func (s *session) revoke(id string) error {
	if _, err := s.tokens.Revoke(context.Background(), &pb.TokenServiceRevokeRequest{Id: id}); err != nil {
		return fmt.Errorf("revoke the token that was made, id %s, which was not saved: revoke it on the web page: %w", id, callError(s.base, err))
	}
	return nil
}

// end logs out of the session. A session that is not ended ends on its own,
// auth.SessionLifetime after its login.
func (s *session) end() error {
	if _, err := s.auth.Logout(context.Background(), &pb.AuthServiceLogoutRequest{}); err != nil {
		return fmt.Errorf("log out of the session that made the token, which ends on its own %d days after the login: %w", auth.SessionLifetime/(24*time.Hour), callError(s.base, err))
	}
	return nil
}
