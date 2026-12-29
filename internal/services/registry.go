package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/storage"
)

// The cluster's registry (ociregistry), which the services serve at /v2/ on
// their port, to calls that carry the token: from their copy in charge of
// its Cluster folder (clusterfiles.go), through the calls a FUSE mount of
// the folder would make, so the copy logs every change and streams it to
// the other copies. Only the services in charge of the folder serve it, and
// sweep it; the others answer that it is elsewhere.

// registryKey is the registry's Cluster folder.
var registryKey = folderKey{container: records.RegistryName, path: records.RegistryFolder}

// sweepInterval is how often the services in charge sweep the registry
// (ociregistry.Server.Sweep).
const sweepInterval = 10 * time.Minute

// clusterRegistry is the registry, as these services serve it from their
// copy in charge of its folder, which clusterFolders keeps.
type clusterRegistry struct {
	clusterFolders *clusterFolders
	log            *slog.Logger
	sweeps         *failurelog.Log[struct{}]

	mu     sync.Mutex
	copy   *storage.CopyInCharge // the copy server serves
	server *ociregistry.Server
}

func newClusterRegistry(s *clusterFolders, log *slog.Logger) *clusterRegistry {
	return &clusterRegistry{clusterFolders: s, log: log, sweeps: failurelog.New[struct{}](log, slog.LevelWarn, "")}
}

// current returns the registry served from this node's copy in charge of
// its folder, or nil while none is open. Each copy opened gets a server of
// its own, whose locks order the calls to that copy alone: the copy is
// opened anew as its generation changes, or once it broke, and only once
// the copy before has closed, which fails every call to it from then on.
// The copy is taken under c.mu, so a call that took the copy before can't
// make a server of it after.
func (c *clusterRegistry) current() *ociregistry.Server {
	c.mu.Lock()
	defer c.mu.Unlock()
	open := c.clusterFolders.copyInCharge(registryKey)
	if open == nil {
		return nil
	}
	if open != c.copy {
		c.copy, c.server = open, ociregistry.New(clusterFiles{key: registryKey, copy: open, clusterFolders: c.clusterFolders}, c.clusterFolders.clock, c.log)
	}
	return c.server
}

// requireRegistryToken is requireToken for the registry, a handler that
// isn't Connect's, which no interceptor covers: it answers 401 UNAUTHORIZED,
// in the protocol's error, to every call that does not carry token in
// TokenHeader, and serves the others with next.
func requireRegistryToken(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isToken(r.Header.Get(TokenHeader), token) {
			ociregistry.WriteError(w, http.StatusUnauthorized, ociregistry.CodeUnauthorized, noToken)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ServeHTTP serves a call to the registry from the copy in charge now, or
// answers that the registry is elsewhere.
func (c *clusterRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	server := c.current()
	if server == nil {
		ociregistry.WriteError(w, http.StatusServiceUnavailable, ociregistry.CodeUnavailable, "the registry's copy in charge is on another node")
		return
	}
	r.Body = registryBody{r.Body}
	server.ServeHTTP(w, r)
}

// registryBody is the body of a call to the registry. A read that fails as
// the services stop (errReadingEnded) fails unavailable
// (ociregistry.ErrUnavailable): the call is answered 503, and its client
// calls again, at the services in charge then.
type registryBody struct{ io.ReadCloser }

func (b registryBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, errReadingEnded) {
		err = fmt.Errorf("%w: %w", ociregistry.ErrUnavailable, err)
	}
	return n, err
}

// sweep sweeps the registry as each tick comes, while this node's copy of
// its folder is in charge, until ctx ends. A sweep that fails is logged,
// once until one works again.
func (c *clusterRegistry) sweep(ctx context.Context, ticks <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
		server := c.current()
		if server == nil {
			continue
		}
		err := server.Sweep(ctx, c.clusterFolders.pinnedImages())
		switch {
		case ctx.Err() != nil:
			return
		case errors.Is(err, ociregistry.ErrUnavailable):
			// The copy closed under the sweep: the next sweep is of the copy
			// in charge then, if it is this node's.
		case err != nil:
			c.sweeps.Failed(struct{}{}, "services: sweeping the registry failed: the next sweep tries again", err)
		default:
			c.sweeps.Recovered(struct{}{}, "services: sweeping the registry works again")
		}
	}
}
