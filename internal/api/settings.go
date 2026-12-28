package api

import (
	"context"
	"strconv"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// settingsService is SettingsService: the cluster's settings.
type settingsService struct{ node Node }

func (s settingsService) Get(context.Context, *pb.SettingsServiceGetRequest) (*pb.SettingsServiceGetResponse, error) {
	settings, err := records.Settings(s.node.Store())
	if err != nil {
		return nil, err
	}
	return &pb.SettingsServiceGetResponse{Settings: settings}, nil
}

func (s settingsService) Set(_ context.Context, req *pb.SettingsServiceSetRequest) (*pb.SettingsServiceSetResponse, error) {
	change := req.GetSettings()
	if change == nil || change.GitPort == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "api: no setting is named")
	}
	if err := records.CheckPort(change.GetGitPort()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "api: the git port: "+err.Error()).WithCause(err)
	}
	value, err := proto.Marshal(&pb.SettingRecord{Name: records.SettingGitPort, Value: strconv.FormatUint(uint64(change.GetGitPort()), 10)})
	if err != nil {
		return nil, err
	}
	if err := s.node.Write(store.Key{Kind: store.KindSetting, ID: records.SettingGitPort}, value); err != nil {
		return nil, err
	}
	settings, err := records.Settings(s.node.Store())
	if err != nil {
		return nil, err
	}
	return &pb.SettingsServiceSetResponse{Settings: settings}, nil
}
