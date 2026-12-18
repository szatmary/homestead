package join

import (
	"context"
	"fmt"
	"slices"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// The values of a worker's containers' secrets: a worker keeps none. Its
// member list names each one's value ID (Members), and it asks the node it
// follows for a value when it needs one (SecretValue), under one rule: a
// node may have the value of a secret that a container assigned to it names
// (namedFor), and of no other.

// SecretValue gives the calling node the value of a container's secret, and
// its value ID, as this node, which holds a store, reads it
// (Deps.SecretValue): see peer.proto. It must be served behind
// transport.RequireNode. It answers PermissionDenied, naming the caller
// and the secret, unless a container assigned to the caller names the
// secret (namedFor), before it reads anything of the secret; any other
// refusal is Deps.SecretValue's, with its code and words. No error holds a
// value.
func (s *Server) SecretValue(ctx context.Context, req *pb.SecretValueRequest) (*pb.SecretValueResponse, error) {
	caller, ok := transport.NodeFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeInternal, "join: SecretValue names no calling node: it must be served behind transport.RequireNode")
	}
	name := req.GetName()
	workloads, err := s.d.Store().List(store.KindWorkload)
	if err != nil {
		return nil, storeError(err)
	}
	assignments, err := s.d.Store().List(store.KindAssignment)
	if err != nil {
		return nil, storeError(err)
	}
	named, err := namedFor(caller, workloads, assignments)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(named, name) {
		return nil, connect.NewError(connect.CodePermissionDenied, fmt.Sprintf("join: no container assigned to node %s names the secret %s", caller, name))
	}
	value, valueID, err := s.d.SecretValue(ctx, name)
	if err != nil {
		return nil, err
	}
	return &pb.SecretValueResponse{Value: value, ValueId: valueID}, nil
}

// namedFor returns the names of the secrets that a container among
// workloads names, if one of assignments assigns it to caller, in order,
// each once: those whose values caller may have, and of no other secret,
// and so never of one of the cluster's own, which no container may name
// (records.Check).
func namedFor(caller uuid.UUID, workloads, assignments []store.Record) ([]string, error) {
	assigned := map[string]bool{} // the containers assigned to caller
	for _, r := range assignments {
		a, err := records.CheckedAssignment(r)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, "join: "+err.Error()).WithCause(err)
		}
		if slices.Contains(a.Nodes, caller) {
			assigned[a.Name] = true
		}
	}
	var named []string
	for _, r := range workloads {
		if !assigned[r.Key.ID] {
			continue
		}
		w, err := records.CheckedWorkload(r)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, "join: "+err.Error()).WithCause(err)
		}
		for _, use := range w.Secrets {
			named = append(named, use.Name)
		}
	}
	slices.Sort(named)
	return slices.Compact(named), nil
}
