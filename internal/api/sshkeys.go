package api

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// sshKeyService is SSHKeyService: the public keys that may push and fetch
// the image recipes over SSH.
type sshKeyService struct{ node Node }

func (s sshKeyService) Add(_ context.Context, req *pb.SSHKeyServiceAddRequest) (*pb.SSHKeyServiceAddResponse, error) {
	line := strings.TrimSpace(req.GetPublicKey())
	key, comment, options, _, err := ssh.ParseAuthorizedKey([]byte(line))
	_, certificate := key.(*ssh.Certificate)
	if err != nil || strings.Contains(line, "\n") || len(options) > 0 || certificate {
		return nil, connect.NewError(connect.CodeInvalidArgument, "api: not one public key, as a .pub file holds it")
	}
	name := cmp.Or(req.GetName(), comment)
	if err := records.CheckName(name); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "api: the key's name: "+err.Error()).WithCause(err)
	}
	id := records.SSHKeyID(key)
	rec := &pb.SSHKeyRecord{Name: name, PublicKey: records.SSHKeyLine(key), Created: timestamppb.New(s.node.Clock().Now())}
	value, err := proto.Marshal(rec)
	if err != nil {
		return nil, err
	}
	_, err = s.node.WriteIf(records.SSHKeyKey(id), value, func(_ store.Record, ok bool) error {
		if ok {
			return connect.NewError(connect.CodeAlreadyExists, "api: the key was added already")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &pb.SSHKeyServiceAddResponse{Key: sshKeyOf(records.SSHKey{ID: id, Public: key, Record: rec})}, nil
}

// List returns every key, oldest first; keys added at the same time, in order
// of id.
func (s sshKeyService) List(context.Context, *pb.SSHKeyServiceListRequest) (*pb.SSHKeyServiceListResponse, error) {
	keys, err := records.SSHKeys(s.node.Store())
	if err != nil {
		return nil, err
	}
	slices.SortFunc(keys, func(a, b records.SSHKey) int {
		return cmp.Or(a.Record.GetCreated().AsTime().Compare(b.Record.GetCreated().AsTime()), cmp.Compare(a.ID, b.ID))
	})
	resp := &pb.SSHKeyServiceListResponse{}
	for _, k := range keys {
		resp.Keys = append(resp.Keys, sshKeyOf(k))
	}
	return resp, nil
}

func (s sshKeyService) Remove(_ context.Context, req *pb.SSHKeyServiceRemoveRequest) (*pb.SSHKeyServiceRemoveResponse, error) {
	err := s.node.DeleteIf(records.SSHKeyKey(req.GetId()), func(_ store.Record, ok bool) error {
		if !ok {
			return connect.Errorf(connect.CodeNotFound, "api: no SSH key has the id %q", req.GetId())
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &pb.SSHKeyServiceRemoveResponse{}, nil
}

// sshKeyOf describes k.
func sshKeyOf(k records.SSHKey) *pb.SSHKey {
	return &pb.SSHKey{Id: k.ID, Name: k.Record.GetName(), Fingerprint: ssh.FingerprintSHA256(k.Public), Created: k.Record.GetCreated()}
}
