package api

import (
	"context"
	"fmt"
	"net/http"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/auth"
)

// authService is AuthService: the admin's browser sessions, and the admin
// password (spec §15, "Setup and login").
type authService struct {
	auth *auth.Service
}

func (s authService) Login(ctx context.Context, req *pb.AuthServiceLoginRequest) (*pb.AuthServiceLoginResponse, error) {
	addr, err := callerAddr(ctx)
	if err != nil {
		return nil, err
	}
	cookie, err := s.auth.Login(req.GetPassword(), addr)
	if err != nil {
		return nil, err
	}
	if err := setCookie(ctx, cookie); err != nil {
		return nil, err
	}
	return &pb.AuthServiceLoginResponse{}, nil
}

// Logout ends the session whose cookie the call carries, which
// NewInterceptor has found to be a live session.
func (s authService) Logout(ctx context.Context, _ *pb.AuthServiceLogoutRequest) (*pb.AuthServiceLogoutResponse, error) {
	h, err := credentials(ctx)
	if err != nil {
		return nil, err
	}
	session, err := (&http.Request{Header: h}).Cookie(auth.SessionCookie)
	if err != nil {
		return nil, fmt.Errorf("%w: the call carries no session cookie: %w", auth.ErrUnauthenticated, err)
	}
	cleared, err := s.auth.Logout(session.Value)
	if err != nil {
		return nil, err
	}
	if err := setCookie(ctx, cleared); err != nil {
		return nil, err
	}
	return &pb.AuthServiceLogoutResponse{}, nil
}

func (s authService) ChangePassword(ctx context.Context, req *pb.AuthServiceChangePasswordRequest) (*pb.AuthServiceChangePasswordResponse, error) {
	addr, err := callerAddr(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.auth.ChangePassword(req.GetOldPassword(), req.GetNewPassword(), addr); err != nil {
		return nil, err
	}
	return &pb.AuthServiceChangePasswordResponse{}, nil
}

// setCookie has the response of the call whose context ctx is set cookie.
// A cookie that is not valid is an error, and nothing is set.
func setCookie(ctx context.Context, cookie *http.Cookie) error {
	if err := cookie.Valid(); err != nil {
		return fmt.Errorf("api: the session cookie: %w", err)
	}
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return fmt.Errorf("api: the call has no call information to set the cookie %s in", cookie.Name)
	}
	info.ResponseHeader().Add("Set-Cookie", cookie.String())
	return nil
}
