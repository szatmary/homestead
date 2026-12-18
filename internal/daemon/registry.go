package daemon

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/api"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/services"
)

// The cluster's registry is served by the services in charge of its Synced
// folder (services/registry.go), and reached through any node:
//   - its port takes pushes and pulls at /v2/, from anyone, which need the
//     admin password once one is set, in a Basic login under any user
//     name (originPublic);
//   - its loopback port (Config.RegistryAddr) takes pulls alone, from its
//     machine, which need no login: the account's Podman pulls the
//     cluster's images there (originLoopback);
//   - the daemon makes calls of its own, of any method, with no login
//     either (registryClient).
//
// Each call goes where routeToRegistry says: to this node's services, if
// their copy of the folder is in charge, and its login is checked here; or
// over the node client to the node whose copy is, under servicesPrefix,
// naming where it came in (RegistryOriginHeader), and a public call's
// caller (api.ForwardedForHeader), and that node checks its login
// (intoRegistry). Only a node that holds the store keeps a copy, and can
// check a login: a worker sends every call on.

// RegistryOriginHeader names, on a call of the registry that a node sends
// on to the node whose services are in charge of its folder, where the call
// came in: originPublic or originLoopback. The node it came in at sets it,
// whatever the caller sent, and the node it goes to trusts it on a node
// connection alone, and drops it before its services.
const RegistryOriginHeader = "Homestead-Registry-Origin"

// Where a call of the registry came in, which decides whether it needs a
// login.
const (
	// originPublic is a call to a node's port, from anyone: a push or a
	// pull, which needs the admin password once one is set (admitted).
	originPublic = "public"
	// originLoopback is a pull on a node's loopback port, from its machine,
	// or the daemon's own call (registryClient): neither needs a login.
	originLoopback = "loopback"
)

// registryOwnHeaders are the headers of a call of the registry that the
// services and the nodes read: a call carries none of its caller's.
var registryOwnHeaders = []string{
	services.TokenHeader, services.CallerNodeHeader, services.TargetNodeHeader,
	RegistryOriginHeader, api.ForwardedForHeader,
}

// basicChallenge asks a registry client for a Basic login: any user name,
// and the admin password.
const basicChallenge = `Basic realm="Homestead"`

// setRegistryOwner keeps the node whose copy of the registry's folder is in
// charge, as synced, the synced records this node takes in, name it: none,
// if none names it.
func (c *Core) setRegistryOwner(synced []records.Synced) {
	for _, r := range synced {
		if r.Name == records.RegistryName {
			c.registryOwner.Store(&r.Owner)
			return
		}
	}
	c.registryOwner.Store(nil)
}

// registryRoute is where a call of the registry goes from this node: its
// path, under base's, at base's scheme and host, through next.
type registryRoute struct {
	here bool // to this node's own services
	base url.URL
	next http.RoundTripper
}

// to returns where a call of the registry at path goes.
func (rt registryRoute) to(path string) *url.URL {
	return &url.URL{Scheme: rt.base.Scheme, Host: rt.base.Host, Path: rt.base.Path + path}
}

// ownServices is the route of a call of the registry to this node's
// services, through their port's client, which sends the token.
func (c *Core) ownServices() registryRoute {
	return registryRoute{
		here: true,
		base: url.URL{Scheme: c.servicesURL.Scheme, Host: c.servicesURL.Host},
		next: c.cfg.Services.HTTP().Transport,
	}
}

// routeToRegistry returns where a call of the registry goes from this node,
// by the synced records it took in last (setRegistryOwner): to its own
// services, if their copy of the registry's folder is in charge; or else,
// over the node client, to the node whose copy is, under servicesPrefix
// (intoRegistry). It is an error while no copy is in charge, or the one in
// charge is on a node removed, or one whose address isn't known, or on this
// node while it holds no store, and runs no services.
func (c *Core) routeToRegistry() (registryRoute, error) {
	owner := c.registryOwner.Load()
	switch {
	case owner == nil:
		return registryRoute{}, errors.New("daemon: no copy of the registry's folder is in charge yet")
	case *owner == c.id.ID && c.held.Load() == nil:
		return registryRoute{}, errors.New("daemon: this node's copy of the registry's folder is in charge, but the node holds no store now, and runs no services")
	case *owner == c.id.ID:
		return c.ownServices(), nil
	}
	if state, _ := c.view.state(*owner); state == pb.NodeState_NODE_STATE_REMOVED {
		return registryRoute{}, fmt.Errorf("daemon: the registry's copy in charge is on %s, which was removed", c.nodeLabel(*owner))
	}
	addr, known := c.addressOf(*owner)
	if !known {
		return registryRoute{}, fmt.Errorf("daemon: the registry's copy in charge is on %s, whose address isn't known", c.nodeLabel(*owner))
	}
	return registryRoute{
		base: url.URL{Scheme: "https", Host: addr, Path: servicesPrefix},
		next: callsTo{node: *owner, next: c.h3.Client.Transport},
	}, nil
}

// enterRegistry serves the calls of the registry that come in at this node
// from origin: its port's, originPublic, or its loopback port's,
// originLoopback, which takes GET and HEAD alone, and answers any other
// method 405 UNSUPPORTED. Each goes where routeToRegistry says, its login
// checked here if it goes to this node's services (admitted), and is
// answered 503 UNAVAILABLE if it can't go. Why is logged, once until it
// changes, and again once a call goes.
func (c *Core) enterRegistry(origin string) http.Handler {
	failures := failurelog.New[struct{}](c.cfg.Log, slog.LevelWarn, "")
	sent := registrySent{
		failed: func(err error) {
			failures.Failed(struct{}{}, "daemon: the registry's calls at this node fail", err)
		},
		worked: func() { failures.Recovered(struct{}{}, "daemon: the registry's calls at this node work again") },
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin == originLoopback && r.Method != http.MethodGet && r.Method != http.MethodHead {
			ociregistry.WriteError(w, http.StatusMethodNotAllowed, ociregistry.CodeUnsupported, "the loopback port takes pulls alone: push to a node's port")
			return
		}
		caller, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			c.registryFailed(w, fmt.Errorf("daemon: the caller's address %q is not host:port: %w", r.RemoteAddr, err))
			return
		}
		route, err := c.routeToRegistry()
		if err != nil {
			sent.failed(err)
			registryUnavailable(w, r, err.Error())
			return
		}
		if route.here && origin == originPublic && !c.admitted(w, r, caller) {
			return
		}
		c.sendToRegistry(w, r, r.URL.Path, route, sent, func(h http.Header) {
			for _, k := range registryOwnHeaders {
				h.Del(k)
			}
			if route.here || origin != originPublic {
				h.Del("Authorization") // no node checks it
			}
			if !route.here {
				h.Set(RegistryOriginHeader, origin)
				if origin == originPublic {
					h.Set(api.ForwardedForHeader, caller)
				}
			}
		})
	})
}

// intoRegistry serves a node's call of the registry, under servicesPrefix,
// which it sent on from where the call came in (enterRegistry): served
// behind the peer checks (transport.RequireNode), its RegistryOriginHeader
// and api.ForwardedForHeader are a node's. It goes to this node's
// services, its login checked here if it is public, by its caller's
// address (admitted). One that names no origin, or a public one with no
// caller, is a node's mistake: 500 UNKNOWN, and logged.
func (c *Core) intoRegistry() http.Handler {
	failures := failurelog.New[struct{}](c.cfg.Log, slog.LevelWarn, "")
	sent := registrySent{
		failed: func(err error) {
			failures.Failed(struct{}{}, "daemon: the registry's calls into the services fail", err)
		},
		worked: func() { failures.Recovered(struct{}{}, "daemon: the registry's calls into the services work again") },
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin, caller := r.Header.Get(RegistryOriginHeader), r.Header.Get(api.ForwardedForHeader)
		switch {
		case origin == originLoopback:
		case origin == originPublic && caller != "":
			if !c.admitted(w, r, caller) {
				return
			}
		default:
			c.registryFailed(w, fmt.Errorf("daemon: a node's call of the registry names the origin %q in %s, and the caller %q in %s", origin, RegistryOriginHeader, caller, api.ForwardedForHeader))
			return
		}
		c.sendToRegistry(w, r, strings.TrimPrefix(r.URL.Path, servicesPrefix), c.ownServices(), sent, func(h http.Header) {
			for _, k := range registryOwnHeaders {
				h.Del(k)
			}
			h.Del("Authorization")
		})
	})
}

// noRegistry refuses a node's call of the registry on a worker, which runs
// no services: 503 UNAVAILABLE.
var noRegistry = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	ociregistry.WriteError(w, http.StatusServiceUnavailable, ociregistry.CodeUnavailable, "this node is a worker, which runs no services")
})

// registrySent is what the forwarding of a call of the registry logs.
type registrySent struct {
	failed func(err error)
	worked func()
}

// sendToRegistry sends r, a call of the registry at path, on as route says,
// with its headers as header sets them, and copies the answer to w. One
// that can't be made is logged by sent, and answered as registryUnavailable
// says.
func (c *Core) sendToRegistry(w http.ResponseWriter, r *http.Request, path string, route registryRoute, sent registrySent, header func(http.Header)) {
	forward(w, r, forwarding{
		what:        "a call of the registry",
		to:          route.to(path),
		next:        route.next,
		log:         c.cfg.Log,
		header:      header,
		failed:      sent.failed,
		worked:      sent.worked,
		unavailable: registryUnavailable,
	})
}

// registryUnavailable answers a call of the registry that can't be sent on
// now: 503 UNAVAILABLE, which a client tries again after. It names neither
// the node nor why: the node logs that.
func registryUnavailable(w http.ResponseWriter, _ *http.Request, _ string) {
	ociregistry.WriteError(w, http.StatusServiceUnavailable, ociregistry.CodeUnavailable, "the registry can't be reached now: try again")
}

// admitted reports whether r, a public call of the registry from the caller
// at the IP address caller, may go on: it may with no admin password set,
// or with it in a Basic login, under any user name, as auth checks it
// (auth.Service.CheckAdminPassword). Otherwise it answers r: 401
// UNAUTHORIZED, with the challenge, with no login or a wrong password; 429
// TOOMANYREQUESTS while the caller's address waits after a wrong one, as at
// the page's login; or 500 UNKNOWN, logged, if the check fails.
func (c *Core) admitted(w http.ResponseWriter, r *http.Request, caller string) bool {
	set, err := c.auth.PasswordSet()
	if err != nil {
		c.registryFailed(w, fmt.Errorf("daemon: check whether an admin password is set: %w", err))
		return false
	}
	if !set {
		return true
	}
	_, password, ok := r.BasicAuth()
	if !ok {
		challenge(w, "log in with the admin password")
		return false
	}
	addr, err := api.AttemptAddr(caller)
	if err != nil {
		c.registryFailed(w, err)
		return false
	}
	switch err := c.auth.CheckAdminPassword(password, addr); {
	case err == nil:
		return true
	case errors.Is(err, auth.ErrBadPassword):
		challenge(w, "wrong password")
	case errors.Is(err, auth.ErrRateLimited):
		ociregistry.WriteError(w, http.StatusTooManyRequests, ociregistry.CodeTooManyRequests, "too many logins: wait a few seconds")
	default:
		c.registryFailed(w, fmt.Errorf("daemon: check a registry client's login: %w", err))
	}
	return false
}

// challenge answers a public call of the registry 401 UNAUTHORIZED, with
// message, asking for a Basic login.
func challenge(w http.ResponseWriter, message string) {
	w.Header().Set("WWW-Authenticate", basicChallenge)
	ociregistry.WriteError(w, http.StatusUnauthorized, ociregistry.CodeUnauthorized, message)
}

// registryFailed answers a call of the registry 500 UNKNOWN, saying only
// "internal error", and logs err.
func (c *Core) registryFailed(w http.ResponseWriter, err error) {
	c.cfg.Log.Error("a call of the registry failed", "err", err)
	ociregistry.WriteError(w, http.StatusInternalServerError, ociregistry.CodeUnknown, "internal error")
}

// registryClient returns a client of the registry for this daemon's own
// calls, of any method, which need no login (originLoopback): whatever host
// a call's URL names, its path and query go where routeToRegistry says. A
// call that can't go there is an error.
func (c *Core) registryClient() *http.Client {
	return &http.Client{Transport: registryTransport{c: c}}
}

// registryTransport is registryClient's RoundTripper.
type registryTransport struct{ c *Core }

func (t registryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	route, err := t.c.routeToRegistry()
	if err != nil {
		if req.Body != nil {
			err = errors.Join(err, req.Body.Close()) // a RoundTripper closes it, whatever comes of the call
		}
		return nil, err
	}
	out := req.Clone(req.Context())
	out.URL = route.to(req.URL.Path)
	out.URL.RawQuery = req.URL.RawQuery
	out.Host = ""
	for _, k := range registryOwnHeaders {
		out.Header.Del(k)
	}
	if !route.here {
		out.Header.Set(RegistryOriginHeader, originLoopback)
	}
	return route.next.RoundTrip(out)
}
