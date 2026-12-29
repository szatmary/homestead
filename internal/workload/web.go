package workload

import (
	"cmp"
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/quadlet"
)

// How often a running container's port is tried: every webInterval, and,
// while it has run for less than that, every webStartInterval, as it may not
// listen yet. One that has not answered once it has run for webStartWindow is
// taken to serve no web page, and left for webRareInterval: what isn't HTTP,
// as SSH or a database, would log each try.
const (
	webStartInterval = 10 * time.Second
	webInterval      = time.Minute
	webStartWindow   = 10 * time.Minute
	webRareInterval  = time.Hour
	webTick          = 5 * time.Second // how often it is looked whether one is due
)

const (
	webTimeout = 5 * time.Second // of one try; a small node's TLS takes seconds
	webAtOnce  = 4               // the most containers tried at once
)

// WebPage is a web page that a container serves on its node.
type WebPage struct {
	Port  uint16
	HTTPS bool   // else HTTP
	Path  string // starts "/"
}

// WebProbe says whether t answers HTTP, over TLS if https, asked for by
// name, the node's, as a browser asks.
type WebProbe func(ctx context.Context, t quadlet.WebTarget, name string, https bool) bool

// ProbeHTTP is the WebProbe of a real node. It takes any answer, but a 400
// to plain HTTP, which is how a server of HTTPS refuses it. It reads the
// headers alone, follows no redirect, and checks no certificate, as it dials
// its own node and sends nothing.
func ProbeHTTP(ctx context.Context, t quadlet.WebTarget, name string, https bool) bool {
	port := strconv.Itoa(int(t.Port))
	scheme := "http://"
	if https {
		scheme = "https://"
	}
	// The URL gives the TLS ServerName and the Host; the dial goes to the
	// target's address, whatever the name resolves to. A browser sends a host
	// name in lower case, and a server may refuse any other.
	name = strings.ToLower(name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+net.JoinHostPort(name, port)+t.Path, nil)
	if err != nil {
		return false
	}
	client := &http.Client{
		Timeout: webTimeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(t.Address, port))
			},
			DisableKeepAlives:      true,
			MaxResponseHeaderBytes: 32 << 10,
			TLSClientConfig:        &tls.Config{InsecureSkipVerify: true},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return false // no web page answers there
	}
	resp.Body.Close()
	return https || resp.StatusCode != http.StatusBadRequest
}

// WebWatcher finds the web pages that a Reconciler's running containers
// serve.
type WebWatcher struct {
	reconciler *Reconciler
	name       string // the node's, which a browser opens
	probe      WebProbe
	clock      clock.Clock

	mu    sync.Mutex
	found map[string]webSeen // by container
}

// webSeen is what the tries of a container's ports found, in one run.
type webSeen struct {
	since   time.Time // the RunningSince of the run tried
	targets []quadlet.WebTarget
	ports   []webPort // of each of targets
}

// webPort is what the tries of one target found.
type webPort struct {
	at       time.Time // when it was last tried; zero if never
	up       bool      // it answered then
	answered bool      // it has answered in this run
	https    bool      // how it last answered
}

// due says whether p is to be tried at now, in a run since since.
func (p webPort) due(now, since time.Time) bool {
	every := webInterval
	switch run := now.Sub(since); {
	case run < webInterval:
		every = webStartInterval
	case !p.answered && run >= webStartWindow:
		every = webRareInterval
	}
	return p.at.IsZero() || now.Sub(p.at) >= every
}

// of says whether v is of the run since since, with targets.
func (v webSeen) of(since time.Time, targets []quadlet.WebTarget) bool {
	return v.since.Equal(since) && slices.Equal(v.targets, targets)
}

// pages returns the pages that answered, by port, then path.
func (v webSeen) pages() []WebPage {
	var pages []WebPage
	for i, p := range v.ports {
		if p.up {
			pages = append(pages, WebPage{v.targets[i].Port, p.https, v.targets[i].Path})
		}
	}
	slices.SortFunc(pages, func(a, b WebPage) int {
		return cmp.Or(cmp.Compare(a.Port, b.Port), cmp.Compare(a.Path, b.Path))
	})
	return pages
}

// NewWebWatcher returns the WebWatcher of r's containers, which tries ports
// with probe.
func NewWebWatcher(r *Reconciler, name string, probe WebProbe, c clock.Clock) *WebWatcher {
	return &WebWatcher{reconciler: r, name: name, probe: probe, clock: c, found: map[string]webSeen{}}
}

// Run tries the ports of the running containers that are due, until ctx
// ends. It returns nil.
func (w *WebWatcher) Run(ctx context.Context) error {
	tick := w.clock.NewTicker(webTick)
	defer tick.Stop()
	for {
		w.look(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C():
		}
	}
}

// Annotate returns statuses, the Reconciler's, each running one with the
// pages found in its run.
func (w *WebWatcher) Annotate(statuses []Status) []Status {
	targets := w.targets()
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, s := range statuses {
		if v, ok := w.found[s.Name]; ok && s.State == StateRunning && v.of(s.RunningSince, targets[s.Name]) {
			statuses[i].Web = v.pages()
		}
	}
	return statuses
}

// targets returns where to look for each listed container's pages. A port
// that a container names, on another's network, is that container's, and not
// also the other's, which publishes it, and is dialed where that publishes it.
func (w *WebWatcher) targets() map[string][]quadlet.WebTarget {
	w.reconciler.mu.Lock()
	defer w.reconciler.mu.Unlock()
	type published struct {
		by   string
		port uint16
	}
	claimed := map[published]bool{}
	address := map[published]string{} // where the node dials it
	for _, s := range w.reconciler.list {
		for _, t := range s.Web {
			if s.NetworkOf != "" {
				claimed[published{s.NetworkOf, t.Port}] = true
			} else {
				address[published{s.Name, t.Port}] = t.Address
			}
		}
	}
	targets := map[string][]quadlet.WebTarget{}
	for _, s := range w.reconciler.list {
		own := slices.DeleteFunc(slices.Clone(s.Web), func(t quadlet.WebTarget) bool { return claimed[published{s.Name, t.Port}] })
		for i, t := range own {
			if at, ok := address[published{s.NetworkOf, t.Port}]; ok {
				own[i].Address = at
			}
		}
		if len(own) > 0 {
			targets[s.Name] = own
		}
	}
	return targets
}

// look tries the ports that are due of each running container, forgets what
// was found of those that don't run, and returns once all are tried.
func (w *WebWatcher) look(ctx context.Context) {
	targets := w.targets()
	now := w.clock.Now()
	found := map[string]webSeen{}
	due := map[string]webSeen{}
	w.mu.Lock()
	for _, s := range w.reconciler.Statuses() {
		t := targets[s.Name]
		if s.State != StateRunning || t == nil {
			continue
		}
		v, ok := w.found[s.Name]
		if ok && v.of(s.RunningSince, t) {
			found[s.Name] = v
		} else {
			v = webSeen{since: s.RunningSince, targets: t, ports: make([]webPort, len(t))}
		}
		if slices.ContainsFunc(v.ports, func(p webPort) bool { return p.due(now, v.since) }) {
			due[s.Name] = v
		}
	}
	w.found = found
	w.mu.Unlock()

	var wg sync.WaitGroup
	slots := make(chan struct{}, webAtOnce)
	for name, v := range due {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			v.ports = w.try(ctx, v, now)
			if ctx.Err() != nil {
				return
			}
			w.mu.Lock()
			defer w.mu.Unlock()
			w.found[name] = v
		})
	}
	wg.Wait()
}

// try returns v's ports with those due at now tried: HTTPS first, then HTTP,
// but the one that answered last first, so that a server isn't sent the
// other each time, to log as a bad request.
func (w *WebWatcher) try(ctx context.Context, v webSeen, now time.Time) []webPort {
	ports := slices.Clone(v.ports) // Annotate reads v's
	for i, p := range ports {
		if !p.due(now, v.since) {
			continue
		}
		https := !p.answered || p.https
		p.at, p.up = now, false
		for _, secure := range []bool{https, !https} {
			if w.probe(ctx, v.targets[i], w.name, secure) {
				p.up, p.answered, p.https = true, true, secure
				break
			}
		}
		ports[i] = p
	}
	return ports
}
