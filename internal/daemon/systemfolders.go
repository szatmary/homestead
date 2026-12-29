package daemon

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
)

// The cluster's system folders (records.SystemFolders), the registry's, the
// KV's and the logs', are Cluster folders of its own, which no container has:
// each is fed, and its copy in charge picked and moved, as a container's
// folders are (clusterFoldersHolders), but none is placed, and nothing mounts
// one. The services in charge of the registry's folder serve the registry
// (registry.go), those in charge of the KV's, the KV (kv.go), and those in
// charge of the logs', the kept logs (keptlogs.go): this node's calls of each
// go where routeToCopyInCharge says, by the owner of each that the
// cluster-folders records name (setSystemOwners).

// clusterFoldersHolders returns ws, the containers, and the system folders after
// them, each as the workload of no container that keeps it: under its
// reserved name, with no callers, and with its fixed creation. They are
// everything whose Cluster folders the services keep, and whose copy in
// charge the leader picks. ws is left as it is.
func clusterFoldersHolders(ws []records.Workload) []records.Workload {
	out := slices.Clip(ws)
	for _, f := range records.SystemFolders {
		out = append(out, records.Workload{Name: f.Name, Cluster: []string{f.Folder}, Created: f.Created})
	}
	return out
}

// setSystemOwners keeps the node whose copy of each system folder is in charge,
// as clusterFolders, the cluster-folders records this node takes in, name them:
// a folder that none names has none.
func (c *Core) setSystemOwners(clusterFolders []records.ClusterFolders) {
	owners := map[string]uuid.UUID{}
	for _, r := range clusterFolders {
		if _, ok := records.SystemFolderNamed(r.Name); ok {
			owners[r.Name] = r.Owner
		}
	}
	c.systemOwners.Store(&owners)
}

// systemOwner returns the node whose copy of the system folder name is in
// charge, as setSystemOwners last kept it; ok is false for none.
func (c *Core) systemOwner(name string) (owner uuid.UUID, ok bool) {
	owners := c.systemOwners.Load()
	if owners == nil {
		return uuid.Nil, false
	}
	owner, ok = (*owners)[name]
	return owner, ok
}

// servicesRoute is where a call to the services in charge of a system
// folder goes from this node: its path, under base's, at base's scheme and
// host, through next, to the services of owner, the node whose copy of the
// folder is in charge.
type servicesRoute struct {
	here  bool // to this node's own services
	owner uuid.UUID
	base  url.URL
	next  http.RoundTripper
}

// to returns where a call at path goes.
func (rt servicesRoute) to(path string) *url.URL {
	return &url.URL{Scheme: rt.base.Scheme, Host: rt.base.Host, Path: rt.base.Path + path}
}

// ownServices is the route of a call to this node's services, through
// their port's client, which sends the token.
func (c *Core) ownServices() servicesRoute {
	return servicesRoute{
		here:  true,
		owner: c.id.ID,
		base:  url.URL{Scheme: c.servicesURL.Scheme, Host: c.servicesURL.Host},
		next:  c.cfg.Services.HTTP().Transport,
	}
}

// routeToCopyInCharge returns where a call to the services in charge of
// the system folder name goes from this node, by the cluster-folders records it
// took in last (setSystemOwners): to its own services, if their copy of
// the folder is in charge; or else, over the node client, to the node
// whose copy is, under servicesPrefix, whose daemon sends it on to its
// services (intoRegistry, intoServices). It is an error, saying so in the
// folder's words (records.SystemFolder), while no copy is in charge, or
// the one in charge is on a node removed, or one whose address isn't
// known, or on this node while it holds no store, and runs no services;
// and for a name that is no system folder's.
func (c *Core) routeToCopyInCharge(name string) (servicesRoute, error) {
	f, ok := records.SystemFolderNamed(name)
	if !ok {
		return servicesRoute{}, fmt.Errorf("daemon: %q is no system folder's name", name)
	}
	owner, ok := c.systemOwner(name)
	switch {
	case !ok:
		return servicesRoute{}, fmt.Errorf("daemon: no copy of the %s is in charge yet", f.Words)
	case owner == c.id.ID && c.held.Load() == nil:
		return servicesRoute{}, fmt.Errorf("daemon: this node's copy of the %s is in charge, but the node holds no store now, and runs no services", f.Words)
	case owner == c.id.ID:
		return c.ownServices(), nil
	}
	if state, _ := c.view.state(owner); state == pb.NodeState_NODE_STATE_REMOVED {
		return servicesRoute{}, fmt.Errorf("daemon: the %s's copy in charge is on %s, which was removed", f.Words, c.nodeLabel(owner))
	}
	addr, known := c.addressOf(owner)
	if !known {
		return servicesRoute{}, fmt.Errorf("daemon: the %s's copy in charge is on %s, whose address isn't known", f.Words, c.nodeLabel(owner))
	}
	return servicesRoute{
		owner: owner,
		base:  url.URL{Scheme: "https", Host: addr, Path: servicesPrefix},
		next:  callsTo{node: owner, next: c.h3.Client.Transport},
	}, nil
}

// copyInCharge returns the client of the services in charge of the system
// folder name, where routeToCopyInCharge says they are now, each call bounded
// by timeout, or its error.
func (c *Core) copyInCharge(name string, timeout time.Duration) (*connect.Client, error) {
	route, err := c.routeToCopyInCharge(name)
	if err != nil {
		return nil, err
	}
	return connect.NewClient(connecthttp.NewTransport(&http.Client{Transport: route.next, Timeout: timeout}, route.to("").String())), nil
}

// notInCharge says whether err, of a call of copyInCharge's client, is that
// the services in charge didn't answer it: their node, or they, can't be
// reached; it timed out; or it is Unavailable, which services answer while
// their copy isn't in charge, as while its charge moves.
func notInCharge(err error) bool {
	answered, ok := errors.AsType[*connect.Error](err)
	code := connect.CodeOf(err)
	return !ok || !answered.IsRemote() || code == connect.CodeUnavailable || code == connect.CodeDeadlineExceeded
}
