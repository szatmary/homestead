package api

import (
	"context"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secretname"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// secretsService is SecretsService: the values the cluster keeps sealed
// (spec §8). No call returns one.
type secretsService struct {
	node Node
}

// Set seals the value under the current data key, and writes it. Before
// sealing, it refuses a name that breaks the rule of secret names
// (records.CheckSecretName, whose error wraps records.ErrInvalidName, which
// codes maps), one of the cluster's own, and a value that is empty or over
// records.MaxSecretBytes (checkSecretValue).
func (s secretsService) Set(_ context.Context, req *pb.SecretsServiceSetRequest) (*pb.SecretsServiceSetResponse, error) {
	name := req.GetName()
	if err := records.CheckSecretName(name); err != nil {
		return nil, err
	}
	if err := callersSecret(name); err != nil {
		return nil, err
	}
	if err := checkSecretValue(name, req.GetValue()); err != nil {
		return nil, err
	}
	dk, err := s.node.Keyring().Current(s.node.Store())
	if err != nil {
		return nil, err
	}
	k, rec, err := secrets.SealRecord(dk, name, req.GetValue())
	if err != nil {
		return nil, err
	}
	if err := s.node.Write(k, rec); err != nil {
		return nil, err
	}
	return &pb.SecretsServiceSetResponse{}, nil
}

// Delete deletes the secret, only if it exists and no container names it:
// the checks and the delete are one step under the node's write lock, as a
// container's save checks that the secrets it names exist. Intake does not
// check a deletion's name, so Delete applies the rule of secret names itself
// (records.CheckSecretName, whose error wraps records.ErrInvalidName, which
// codes maps).
func (s secretsService) Delete(_ context.Context, req *pb.SecretsServiceDeleteRequest) (*pb.SecretsServiceDeleteResponse, error) {
	name := req.GetName()
	if err := records.CheckSecretName(name); err != nil {
		return nil, err
	}
	if err := callersSecret(name); err != nil {
		return nil, err
	}
	err := s.node.DeleteIf(records.SecretKey(name), func(_ store.Record, ok bool) error {
		if !ok {
			return connect.Errorf(connect.CodeNotFound, "api: no secret is called %q", name)
		}
		ws, err := records.Workloads(s.node.Store())
		if err != nil {
			return err
		}
		if users := secretUsers(ws, name); len(users) > 0 {
			return connect.Errorf(connect.CodeFailedPrecondition, "used by %s", strings.Join(users, ", "))
		}
		return nil
	})
	if err != nil {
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
		if !strings.HasPrefix(r.Key.ID, secretname.SystemPrefix) {
			resp.Names = append(resp.Names, r.Key.ID)
		}
	}
	slices.Sort(resp.Names)
	return resp, nil
}

// callersSecret returns nil unless name is one of the cluster's own
// secrets, under secretname.SystemPrefix, which no caller may set or delete
// (PermissionDenied).
func callersSecret(name string) error {
	if strings.HasPrefix(name, secretname.SystemPrefix) {
		return connect.Errorf(connect.CodePermissionDenied, "api: %q is one of the cluster's own secrets, under %q, which no caller may set or delete", name, secretname.SystemPrefix)
	}
	return nil
}
