package api

import (
	"context"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/auth"
)

// setupService is SetupService: setting the admin password with a setup code
// (spec §15, "Setup and login").
type setupService struct {
	auth *auth.Service
}

func (s setupService) Status(context.Context, *pb.SetupServiceStatusRequest) (*pb.SetupServiceStatusResponse, error) {
	needed, err := s.auth.SetupNeeded()
	if err != nil {
		return nil, err
	}
	return &pb.SetupServiceStatusResponse{Needed: needed}, nil
}

func (s setupService) Complete(ctx context.Context, req *pb.SetupServiceCompleteRequest) (*pb.SetupServiceCompleteResponse, error) {
	addr, err := callerAddr(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.auth.CompleteSetup(req.GetCode(), req.GetPassword(), addr); err != nil {
		return nil, err
	}
	return &pb.SetupServiceCompleteResponse{}, nil
}
