package api

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/records"
)

// tokenService is TokenService: the API tokens of scripts and the
// command-line tool (spec §15).
type tokenService struct {
	node Node
	auth *auth.Service
}

func (s tokenService) Create(_ context.Context, req *pb.TokenServiceCreateRequest) (*pb.TokenServiceCreateResponse, error) {
	if err := records.CheckName(req.GetName()); err != nil {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "api: the token's name: %v", err)
	}
	scope, ok := auth.ScopeOf(req.GetScope())
	if !ok {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "api: the token's scope %v is not one a token may have", req.GetScope())
	}
	plain, rec, err := s.auth.CreateToken(req.GetName(), scope)
	if err != nil {
		return nil, err
	}
	token, err := tokenOf(rec)
	if err != nil {
		return nil, err
	}
	return &pb.TokenServiceCreateResponse{Token: token, Plaintext: plain}, nil
}

// List returns every token, oldest first; tokens made at the same time, in
// order of id.
func (s tokenService) List(context.Context, *pb.TokenServiceListRequest) (*pb.TokenServiceListResponse, error) {
	recs, err := records.Tokens(s.node.Store())
	if err != nil {
		return nil, err
	}
	slices.SortFunc(recs, func(a, b *pb.TokenRecord) int {
		return cmp.Or(a.GetCreated().AsTime().Compare(b.GetCreated().AsTime()), cmp.Compare(a.GetId(), b.GetId()))
	})
	resp := &pb.TokenServiceListResponse{}
	for _, rec := range recs {
		token, err := tokenOf(rec)
		if err != nil {
			return nil, err
		}
		resp.Tokens = append(resp.Tokens, token)
	}
	return resp, nil
}

func (s tokenService) Revoke(_ context.Context, req *pb.TokenServiceRevokeRequest) (*pb.TokenServiceRevokeResponse, error) {
	if err := s.auth.RevokeToken(req.GetId()); err != nil {
		return nil, err
	}
	return &pb.TokenServiceRevokeResponse{}, nil
}

// tokenOf returns the Token that rec, a token record that passed
// records.Check, describes: never the token, nor its hash.
func tokenOf(rec *pb.TokenRecord) (*pb.Token, error) {
	scope, err := auth.ScopeNamed(rec.GetScope())
	if err != nil {
		return nil, fmt.Errorf("api: token %s: %w", rec.GetId(), err)
	}
	return &pb.Token{Id: rec.GetId(), Name: rec.GetName(), Scope: scope.TokenScope(), Created: rec.GetCreated()}, nil
}
