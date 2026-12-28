package workload

import (
	"cmp"
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/quadlet"
)

// How often a running container's ports are tried: every webInterval, and,
// while it has run for less than that, every webStartInterval, as it may not
// listen yet.
const (
	webInterval      = time.Minute
	webStartInterval = 10 * time.Second
	webTick          = 5 * time.Second // how often it is looked whether one is due
)

const (
	webTimeout = 2 * time.Second // of one try
	webPorts   = 16              // the most of a container's that are tried, as a range may publish thousands
	webAtOnce  = 4               // the most containers tried at once
)

// WebPage is a web page that a container serves on its node.
type WebPage struct {
	Port  uint16
	HTTPS bool   // else HTTP
	Path  string // starts "/"
}

// WebProbe says whether t answers HTTP, over TLS if https.
type WebProbe func(ctx context.Context, t quadlet.WebTarget, https bool) bool

// webClient asks for a page, and takes any answer: it reads the headers
// alone, follows no redirect, and checks no certificate, as it asks its own
// node and sends nothing.
var webClient = &http.Client{
	Timeout: webTimeout,
	Transport: &http.Transport{
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 32 << 10,
		TLSClientConfig:        &tls.Config{InsecureSkipVerify: true},
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// ProbeHTTP is the WebProbe of a real node.
func ProbeHTTP(ctx context.Context, t quadlet.WebTarget, https bool) bool {
	scheme := "http://"
	if https {
		scheme = "https://"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+net.JoinHostPort(t.Address, strconv.Itoa(int(t.Port)))+t.Path, nil)
	if err != nil {
		return false
	}
	resp, err := webClient.Do(req)
	if err != nil {
		return false // no web page answers there
	}
	resp.Body.Close()
	return true
}

// WebWatcher finds the web pages that a Reconciler's running containers
// serve.
type WebWatcher struct {
	reconciler *Reconciler
	probe      WebProbe
	clock      clock.Clock

	mu    sync.Mutex
	found map[string]webSeen // by container
}

// webSeen is what the last tries of a container's ports found.
type webSeen struct {
	since   time.Time // the RunningSince of the run tried
	targets []quadlet.WebTarget
	at      time.Time // when they were tried
	pages   []WebPage
}

// of says whether v is of the run since since, with targets.
func (v webSeen) of(since time.Time, targets []quadlet.WebTarget) bool {
	return v.since.Equal(since) && slices.Equal(v.targets, targets)
}

// NewWebWatcher returns the WebWatcher of r's containers, which tries ports
// with probe.
func NewWebWatcher(r *Reconciler, probe WebProbe, c clock.Clock) *WebWatcher {
	return &WebWatcher{reconciler: r, probe: probe, clock: c, found: map[string]webSeen{}}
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
			statuses[i].Web = slices.Clone(v.pages)
		}
	}
	return statuses
}

// targets returns where to look for each listed container's pages.
func (w *WebWatcher) targets() map[string][]quadlet.WebTarget {
	w.reconciler.mu.Lock()
	defer w.reconciler.mu.Unlock()
	targets := map[string][]quadlet.WebTarget{}
	for _, s := range w.reconciler.list {
		if len(s.Web) > 0 {
			targets[s.Name] = s.Web[:min(len(s.Web), webPorts)]
		}
	}
	return targets
}

// look tries the ports of each running container that is due, forgets the
// others', and returns once all are tried.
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
		every := webInterval
		if now.Sub(s.RunningSince) < webInterval {
			every = webStartInterval
		}
		v, ok := w.found[s.Name]
		if ok && v.of(s.RunningSince, t) {
			found[s.Name] = v
			if now.Sub(v.at) < every {
				continue
			}
		} else {
			v = webSeen{since: s.RunningSince, targets: t}
		}
		due[s.Name] = v
	}
	w.found = found
	w.mu.Unlock()

	var wg sync.WaitGroup
	slots := make(chan struct{}, webAtOnce)
	for name, v := range due {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			v.pages, v.at = w.try(ctx, v), now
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

// try returns the pages that answer at v's targets: HTTPS first, then HTTP,
// but the one that answered last first, so that a server isn't sent the
// other each time, to log as a bad request.
func (w *WebWatcher) try(ctx context.Context, v webSeen) []WebPage {
	var pages []WebPage
	for _, t := range v.targets {
		https := true
		if i := slices.IndexFunc(v.pages, func(p WebPage) bool { return p.Port == t.Port && p.Path == t.Path }); i >= 0 {
			https = v.pages[i].HTTPS
		}
		for _, secure := range []bool{https, !https} {
			if w.probe(ctx, t, secure) {
				pages = append(pages, WebPage{t.Port, secure, t.Path})
				break
			}
		}
	}
	slices.SortFunc(pages, func(a, b WebPage) int {
		return cmp.Or(cmp.Compare(a.Port, b.Port), cmp.Compare(a.Path, b.Path))
	})
	return pages
}
