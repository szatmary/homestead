package services

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/records"
)

// The KV (KVService), which the services serve on their port, to calls
// that carry the token: the sealed values of the containers' secrets, each
// a file named by its value's ID in the KV's Synced folder, which they
// read and write in their copy in charge of it (syncedfiles.go), so the
// copy logs every change and streams it to the other copies. Only the
// services in charge of the folder serve it; the others answer
// Unavailable, as their registry answers that it is elsewhere.

// kvKey is the KV's Synced folder.
var kvKey = folderKey{container: records.KVName, path: records.KVFolder}

// valueIDBytes is the number of random bytes a value's ID encodes, in
// lowercase hex: the name of its file.
const valueIDBytes = 16

// kvService is KVService, served from this node's copy in charge of the
// KV's folder, which synced keeps.
type kvService struct{ synced *synced }

var _ pbconnect.KVServiceHandler = kvService{}

// files returns the KV's folder in this node's copy in charge of it, or
// Unavailable while it has none open: another node's copy is in charge, or
// this node's hasn't opened yet.
func (k kvService) files() (syncedFiles, error) {
	open := k.synced.copyInCharge(kvKey)
	if open == nil {
		return syncedFiles{}, connect.NewError(connect.CodeUnavailable, "services: this node's copy of the secret store isn't open in charge")
	}
	return syncedFiles{key: kvKey, copy: open, synced: k.synced}, nil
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

// List names each file of the folder, in order of ID, with its time in the
// copy. Any entry but a value's file is an error: every file of the folder
// is the services' own.
func (k kvService) List(context.Context, *pb.KVListRequest) (*pb.KVListResponse, error) {
	f, err := k.files()
	if err != nil {
		return nil, err
	}
	entries, err := f.ReadDir(".")
	if err != nil {
		return nil, fileFailed(err)
	}
	resp := &pb.KVListResponse{Files: make([]*pb.KVFile, len(entries))}
	for i, e := range entries {
		if !e.Type().IsRegular() || checkValueID(e.Name()) != nil {
			return nil, fmt.Errorf("services: the KV's folder holds %q, which is no value's file", e.Name())
		}
		info, err := e.Info()
		if err != nil {
			return nil, err
		}
		resp.Files[i] = &pb.KVFile{Id: e.Name(), Modified: timestamppb.New(info.ModTime())}
	}
	return resp, nil
}

// checkValueID returns InvalidArgument unless id is a value's ID:
// valueIDBytes in lowercase hex.
func checkValueID(id string) error {
	if len(id) != hex.EncodedLen(valueIDBytes) || strings.Trim(id, "0123456789abcdef") != "" {
		return connect.Errorf(connect.CodeInvalidArgument, "services: %q is not a value's ID, %d lowercase hex digits", id, hex.EncodedLen(valueIDBytes))
	}
	return nil
}

// writeValue makes the file id in f hold sealed, as durably as a Synced
// write is: written under a temp name, a new value's ID, synced, and
// renamed to id, whose folder is synced (syncedFiles.Rename). The temp
// file of a write cut short stays, a file that no secret names, which the
// leader's sweep of the KV deletes.
func writeValue(f syncedFiles, id string, sealed []byte) error {
	b := make([]byte, valueIDBytes)
	rand.Read(b) // never fails (crypto/rand)
	temp := hex.EncodeToString(b)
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
func readValue(f syncedFiles, id string) ([]byte, error) {
	r, err := f.Open(id)
	if err != nil {
		return nil, err
	}
	sealed := make([]byte, r.Size())
	_, err = r.ReadAt(sealed, 0)
	return sealed, errors.Join(err, r.Close())
}

// fileFailed is err, of a call to the KV's folder, as the call is answered
// it: Unavailable if the copy closed under it (syncedFiles.failed), and
// err itself otherwise.
func fileFailed(err error) error {
	if errors.Is(err, ociregistry.ErrUnavailable) {
		return connect.NewError(connect.CodeUnavailable, err.Error())
	}
	return err
}

// valueFailed is fileFailed, for a call of the file id: NotFound if there
// is no such file.
func valueFailed(id string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return connect.Errorf(connect.CodeNotFound, "services: the KV holds no file %s", id)
	}
	return fileFailed(err)
}
