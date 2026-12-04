package api

import (
	"context"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// secretsService is SecretsService: the values the cluster keeps sealed
// (spec §8). No call returns one.
type secretsService struct {
	node Node
}

// Set seals the value under the current data key, and writes it.
func (s secretsService) Set(_ context.Context, req *pb.SecretsServiceSetRequest) (*pb.SecretsServiceSetResponse, error) {
	if err := callersSecret(req.GetName()); err != nil {
		return nil, err
	}
	dk, err := s.node.Keyring().Current(s.node.Store())
	if err != nil {
		return nil, err
	}
	k, rec, err := secrets.SealRecord(dk, req.GetName(), req.GetValue())
	if err != nil {
		return nil, err
	}
	if err := s.node.Write(k, rec, false); err != nil {
		return nil, err
	}
	return &pb.SecretsServiceSetResponse{}, nil
}

func (s secretsService) Delete(_ context.Context, req *pb.SecretsServiceDeleteRequest) (*pb.SecretsServiceDeleteResponse, error) {
	if err := callersSecret(req.GetName()); err != nil {
		return nil, err
	}
	k := store.Key{Kind: store.KindSecret, ID: req.GetName()}
	_, ok, err := s.node.Store().Get(k)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, connect.Errorf(connect.CodeNotFound, "api: no secret is called %q", req.GetName())
	}
	if err := s.node.Delete(k); err != nil {
		return nil, err
	}
	return &pb.SecretsServiceDeleteResponse{}, nil
}

// ListNames returns the names of the secrets, sorted, but the cluster's own.
func (s secretsService) ListNames(context.Context, *pb.SecretsServiceListNamesRequest) (*pb.SecretsServiceListNamesResponse, error) {
	recs, err := s.node.Store().List(store.KindSecret)
	if err != nil {
		return nil, err
	}
	resp := &pb.SecretsServiceListNamesResponse{}
	for _, r := range recs {
		if !strings.HasPrefix(r.Key.ID, secrets.SystemPrefix) {
			resp.Names = append(resp.Names, r.Key.ID)
		}
	}
	slices.Sort(resp.Names)
	return resp, nil
}

// callersSecret returns nil if name is one a caller may set or delete: it
// follows the rule of secret names (records.CheckSecretName, whose error
// wraps records.ErrInvalidName, which codes maps), and is not the cluster's
// own, under secrets.SystemPrefix (PermissionDenied).
//
// Intake checks the name of each record written, but neither call can leave
// the name to it. Delete writes a deletion, whose name intake does not
// check. Set seals the value before it writes, and sealing binds the name
// into what it seals: it refuses a name with a NUL byte, which the rule
// refuses too, with an error of its own, before intake sees the name.
func callersSecret(name string) error {
	if err := records.CheckSecretName(name); err != nil {
		return err
	}
	if strings.HasPrefix(name, secrets.SystemPrefix) {
		return connect.Errorf(connect.CodePermissionDenied, "api: %q is one of the cluster's own secrets, under %q, which no caller may set or delete", name, secrets.SystemPrefix)
	}
	return nil
}
