package api

import (
	"context"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// devicesUnbuilt is the error of the device calls, until they are built.
const devicesUnbuilt = "sharing devices isn't built yet"

func (s nodesService) ShareDevice(context.Context, *pb.NodesServiceShareDeviceRequest) (*pb.NodesServiceShareDeviceResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, devicesUnbuilt)
}

func (s nodesService) UnshareDevice(context.Context, *pb.NodesServiceUnshareDeviceRequest) (*pb.NodesServiceUnshareDeviceResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, devicesUnbuilt)
}
