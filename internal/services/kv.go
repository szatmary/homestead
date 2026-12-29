package services

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/records"
)

// The KV (KVService), which the services serve on their port, to calls
// that carry the token: the sealed values of the containers' secrets, each
// a file named by its value's ID in the KV's Cluster folder, which they
// read and write in their copy in charge of it (clusterfiles.go), so the
// copy logs every change and streams it to the other copies. Only the
// services in charge of the folder serve it; the others answer
// Unavailable, as their registry answers that it is elsewhere.

// kvKey is the KV's Cluster folder.
var kvKey = folderKey{container: records.KVName, path: records.KVFolder}

// kvService is KVService, served from this node's copy in charge of the
// KV's folder, which clusterFolders keeps.
type kvService struct{ clusterFolders *clusterFolders }

var _ pbconnect.KVServiceHandler = kvService{}

// files returns the KV's folder in this node's copy in charge of it, or
// Unavailable (folderInCharge).
func (k kvService) files() (clusterFiles, error) {
	return folderInCharge(k.clusterFolders, kvKey, "secret store")
}

func (k kvService) Put(_ context.Context, req *pb.KVPutRequest) (*pb.KVPutResponse, error) {
	if err := checkValueID(req.GetId()); err != nil {
		return nil, err
	}
	f, err := k.files()
	if err != nil {
		return nil, err
	}
	if err := writeValue(f, req.GetId(), req.GetSealed()); err != nil {
		return nil, fileFailed(err)
	}
	return &pb.KVPutResponse{}, nil
}

func (k kvService) Get(_ context.Context, req *pb.KVGetRequest) (*pb.KVGetResponse, error) {
	if err := checkValueID(req.GetId()); err != nil {
		return nil, err
	}
	f, err := k.files()
	if err != nil {
		return nil, err
	}
	sealed, err := readValue(f, req.GetId())
	if err != nil {
		return nil, valueFailed(req.GetId(), err)
	}
	return &pb.KVGetResponse{Sealed: sealed}, nil
}

func (k kvService) Delete(_ context.Context, req *pb.KVDeleteRequest) (*pb.KVDeleteResponse, error) {
	if err := checkValueID(req.GetId()); err != nil {
		return nil, err
	}
	f, err := k.files()
	if err != nil {
		return nil, err
	}
	if err := f.Remove(req.GetId()); err != nil {
		return nil, valueFailed(req.GetId(), err)
	}
	return &pb.KVDeleteResponse{}, nil
}

// List names each file of the folder, by its ID, in order. Any entry but a
// value's file is an error: every file of the folder is the services' own.
func (k kvService) List(context.Context, *pb.KVListRequest) (*pb.KVListResponse, error) {
	f, err := k.files()
	if err != nil {
		return nil, err
	}
	entries, err := f.ReadDir(".")
	if err != nil {
		return nil, fileFailed(err)
	}
	resp := &pb.KVListResponse{Ids: make([]string, len(entries))}
	for i, e := range entries {
		if !e.Type().IsRegular() || records.CheckValueID(e.Name()) != nil {
			return nil, fmt.Errorf("services: the KV's folder holds %q, which is no value's file", e.Name())
		}
		resp.Ids[i] = e.Name()
	}
	return resp, nil
}

// checkValueID returns InvalidArgument unless id is a value ID
// (records.CheckValueID).
func checkValueID(id string) error {
	if err := records.CheckValueID(id); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, "services: "+err.Error()).WithCause(err)
	}
	return nil
}

// writeValue makes the file id in f hold sealed, as durably as a Cluster
// write is: written under a temp name, a new value ID (records.NewValueID),
// synced, and renamed to id, whose folder is synced (clusterFiles.Rename).
// The temp file of a write cut short stays, a file that no secret names,
// which the leader's sweep of the KV deletes.
func writeValue(f clusterFiles, id string, sealed []byte) error {
	temp := records.NewValueID()
	w, err := f.Create(temp)
	if err != nil {
		return err
	}
	if _, err := w.Write(sealed); err != nil {
		return errors.Join(err, w.Close())
	}
	if err := w.Sync(); err != nil {
		return errors.Join(err, w.Close())
	}
	if err := w.Close(); err != nil {
		return err
	}
	return f.Rename(temp, id)
}

// readValue returns what the file id in f holds.
func readValue(f clusterFiles, id string) ([]byte, error) {
	r, err := f.Open(id)
	if err != nil {
		return nil, err
	}
	sealed := make([]byte, r.Size())
	_, err = r.ReadAt(sealed, 0)
	return sealed, errors.Join(err, r.Close())
}

// valueFailed is fileFailed, for a call of the file id: NotFound if there
// is no such file.
func valueFailed(id string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return connect.Errorf(connect.CodeNotFound, "services: the KV holds no file %s", id)
	}
	return fileFailed(err)
}
