package api

import (
	"context"
	"maps"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secretname"
	"github.com/szatmary/homestead/internal/store"
)

// secretsService is SecretsService: the values the cluster keeps sealed
// (spec §8). No call returns one.
type secretsService struct {
	node    Node
	secrets *recipeSecrets
}

// Set has the node put the value in the KV, and then writes the record that
// names it (storeValues). First, it refuses a name that breaks the rule of
// secret names (records.CheckSecretName, whose error wraps
// records.ErrInvalidName, which codes maps), one of the cluster's own, and
// a value that is empty or over records.MaxSecretBytes (checkSecretValue).
func (s secretsService) Set(ctx context.Context, req *pb.SecretsServiceSetRequest) (*pb.SecretsServiceSetResponse, error) {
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
	recs, err := storeValues(ctx, s.node, map[string][]byte{name: req.GetValue()})
	if err != nil {
		return nil, err
	}
	if err := s.node.Write(recs[0].Key, recs[0].Value); err != nil {
		return nil, err
	}
	return &pb.SecretsServiceSetResponse{}, nil
}

// storeValues has node put each of values, the new values of secrets by
// name, in the KV, in order of name (Node.StoreSecretValue), and returns the
// records that name them, in that order, for the caller to write after: Set,
// and a container's Create or Update. The first value the node can't put
// fails the call with the node's error, before any record is written; the
// values put before it stay in the KV until the leader's sweep deletes
// them, as no record names them.
func storeValues(ctx context.Context, node Node, values map[string][]byte) ([]store.Record, error) {
	names := slices.Sorted(maps.Keys(values))
	recs := make([]store.Record, len(names))
	for i, name := range names {
		r, err := node.StoreSecretValue(ctx, name, values[name])
		if err != nil {
			return nil, err
		}
		recs[i] = r
	}
	return recs, nil
}

// Delete deletes the secret, only if it exists and nothing uses it
// (secretUsers): the checks and the delete are one step under the node's
// write lock, as a container's save checks that the secrets it names exist. Intake does not
// check a deletion's name, so Delete applies the rule of secret names itself
// (records.CheckSecretName, whose error wraps records.ErrInvalidName, which
// codes maps).
func (s secretsService) Delete(ctx context.Context, req *pb.SecretsServiceDeleteRequest) (*pb.SecretsServiceDeleteResponse, error) {
	name := req.GetName()
	if err := records.CheckSecretName(name); err != nil {
		return nil, err
	}
	if err := callersSecret(name); err != nil {
		return nil, err
	}
	err := s.secrets.deleting(ctx, func(uses recipeUses) error {
		return s.node.DeleteIf(records.SecretKey(name), func(_ store.Record, ok bool) error {
			if !ok {
				return connect.Errorf(connect.CodeNotFound, "api: no secret is called %q", name)
			}
			users, err := secretUsers(s.node.Store(), name, "", uses)
			if err != nil {
				return err
			}
			if len(users) > 0 {
				return connect.Errorf(connect.CodeFailedPrecondition, "used by %s", strings.Join(users, ", "))
			}
			return nil
		})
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
