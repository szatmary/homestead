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

// Set sets the settings the request names, once every one of them passes,
// and the ports that would result differ.
func (s settingsService) Set(_ context.Context, req *pb.SettingsServiceSetRequest) (*pb.SettingsServiceSetResponse, error) {
	settings, err := records.Settings(s.node.Store())
	if err != nil {
		return nil, err
	}
	change := req.GetSettings()
	if change == nil {
		change = &pb.ClusterSettings{}
	}
	var named []records.PortSetting
	for _, p := range records.PortSettings {
		port := *p.Field(change)
		if port == nil {
			continue
		}
		if err := records.CheckPort(*port); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, "api: "+p.Name+": "+err.Error()).WithCause(err)
		}
		*p.Field(settings) = port
		named = append(named, p)
	}
	if len(named) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "api: no setting is named")
	}
	if err := records.CheckPortsDiffer(settings); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "api: "+err.Error()).WithCause(err)
	}
	for _, p := range named {
		value, err := proto.Marshal(&pb.SettingRecord{Name: p.Name, Value: strconv.FormatUint(uint64(**p.Field(change)), 10)})
		if err != nil {
			return nil, err
		}
		if err := s.node.Write(store.Key{Kind: store.KindSetting, ID: p.Name}, value); err != nil {
			return nil, err
		}
	}
	if settings, err = records.Settings(s.node.Store()); err != nil {
		return nil, err
	}
	return &pb.SettingsServiceSetResponse{Settings: settings}, nil
}
