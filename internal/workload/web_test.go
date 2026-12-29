package workload

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/quadlet"
)

func target(t *testing.T, addr net.Addr) quadlet.WebTarget {
	t.Helper()
	host, port, err := net.SplitHostPort(addr.String())
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	return quadlet.WebTarget{Address: host, Port: uint16(n), Path: "/"}
}

func TestProbeHTTP(t *testing.T) {
	ctx := context.Background()
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the redirect was followed")
	}))
	defer elsewhere.Close()
	redirects := http.RedirectHandler(elsewhere.URL, http.StatusFound)
	plain, secure := httptest.NewServer(redirects), httptest.NewTLSServer(http.NotFoundHandler())
	defer plain.Close()
	defer secure.Close()

	// A server that speaks first, and no HTTP, as SSH does.
	other, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	go func() {
		for {
			c, err := other.Accept()
			if err != nil {
				return
			}
			fmt.Fprint(c, "SSH-2.0-x\r\n")
			c.Close()
		}
	}()

	// A server that picks its certificate by the name asked for, as Caddy
	// does, and routes by it.
	var sni, host string
	named := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { sni, host = r.TLS.ServerName, r.Host }))
	named.StartTLS()
	defer named.Close()
	at := target(t, named.Listener.Addr())
	want := fmt.Sprintf("hub1.local:%d", at.Port)
	if !ProbeHTTP(ctx, at, "Hub1.local", true) || sni != "hub1.local" || host != want {
		t.Errorf("asked with ServerName %q and Host %q, want %q and %q", sni, host, "hub1.local", want)
	}

	for name, c := range map[string]struct {
		addr        net.Addr
		https, want bool
	}{
		"HTTP":           {plain.Listener.Addr(), false, true},
		"HTTP asked TLS": {plain.Listener.Addr(), true, false},
		// Go answers 400, as nginx does: no page.
		"HTTPS asked plain": {secure.Listener.Addr(), false, false},
		"HTTPS":             {secure.Listener.Addr(), true, true},
		"another, as HTTP":  {other.Addr(), false, false},
		"another, as TLS":   {other.Addr(), true, false},
	} {
		if got := ProbeHTTP(ctx, target(t, c.addr), "hub1.local", c.https); got != c.want {
			t.Errorf("%s: ProbeHTTP = %v, want %v", name, got, c.want)
		}
	}
}

func TestWebWatcher(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := clock.NewFake(start)
	at := func(port uint16) quadlet.WebTarget {
		return quadlet.WebTarget{Address: "127.0.0.1", Port: port, Path: "/"}
	}
	var mu sync.Mutex
	var tries []string
	answers := map[string]bool{}
	probe := func(_ context.Context, t quadlet.WebTarget, _ string, https bool) bool {
		mu.Lock()
		defer mu.Unlock()
		try := fmt.Sprintf("%d %v", t.Port, https)
		tries = append(tries, try)
		return answers[try]
	}
	r := &Reconciler{
		list:     []Spec{{Name: "app", Web: []quadlet.WebTarget{at(22), at(80)}}},
		statuses: []Status{{Name: "app", State: StateRunning, RunningSince: start}},
	}
	w := NewWebWatcher(r, "hub1.local", probe, c)
	look := func(after time.Duration, want ...string) []WebPage {
		t.Helper()
		c.Advance(after)
		tries = nil
		w.look(context.Background())
		if !slices.Equal(tries, want) {
			t.Errorf("after %v: tried %q, want %q", after, tries, want)
		}
		return w.Annotate(r.Statuses())[0].Web
	}

	// Nothing listens yet: looked again soon after a start.
	look(0, "22 true", "22 false", "80 true", "80 false")
	look(5 * time.Second)
	answers["80 false"] = true
	want := []WebPage{{Port: 80, Path: "/"}}
	if got := look(5*time.Second, "22 true", "22 false", "80 true", "80 false"); !slices.Equal(got, want) {
		t.Errorf("pages = %v, want %v", got, want)
	}
	// Later, once a minute, what answered tried first.
	look(time.Minute, "22 true", "22 false", "80 false")
	if got := look(30 * time.Second); !slices.Equal(got, want) {
		t.Errorf("between tries, pages = %v, want %v", got, want)
	}
	// Once the start window is over, what never answered is left an hour,
	// so that a server that isn't HTTP isn't sent junk for ever.
	look(10*time.Minute, "80 false")
	look(time.Minute, "80 false")
	look(time.Hour, "22 true", "22 false", "80 false")
	// What has answered is still looked at each minute, though it stops.
	answers["80 false"] = false
	if got := look(time.Minute, "80 false", "80 true"); got != nil {
		t.Errorf("pages = %v once nothing answers", got)
	}
	look(time.Minute, "80 false", "80 true")
	// A new run's pages aren't the last one's.
	r.statuses[0].RunningSince = c.Now()
	if got := w.Annotate(r.Statuses())[0].Web; got != nil {
		t.Errorf("a new run has pages %v before it was tried", got)
	}
	// Nor has one that isn't running.
	r.statuses[0].State = StateStopped
	if got := look(time.Minute); got != nil {
		t.Errorf("a stopped container has pages %v", got)
	}
}

// A port that a container on another's network names is its own, and not also
// the other's, which publishes it.
func TestWebPagesOnAnothersNetwork(t *testing.T) {
	at := func(port uint16) quadlet.WebTarget {
		return quadlet.WebTarget{Address: "127.0.0.1", Port: port, Path: "/"}
	}
	r := &Reconciler{
		list: []Spec{
			{Name: "app1", NetworkOf: "vpn1", Web: []quadlet.WebTarget{at(8080)}},
			{Name: "other", Web: []quadlet.WebTarget{at(8080)}},
			{Name: "vpn1", Web: []quadlet.WebTarget{{Address: "192.0.2.5", Port: 8080, Path: "/"}, at(9000)}},
		},
	}
	for _, s := range r.list {
		r.statuses = append(r.statuses, Status{Name: s.Name, State: StateRunning})
	}
	probe := func(context.Context, quadlet.WebTarget, string, bool) bool { return true }
	w := NewWebWatcher(r, "hub1.local", probe, clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))
	w.look(context.Background())
	if got := w.targets()["app1"][0].Address; got != "192.0.2.5" {
		t.Errorf("app1's page is looked for at %s, want where vpn1 publishes it", got)
	}
	want := map[string]uint16{"app1": 8080, "other": 8080, "vpn1": 9000}
	for _, s := range w.Annotate(r.Statuses()) {
		if len(s.Web) != 1 || s.Web[0].Port != want[s.Name] {
			t.Errorf("%s has the pages %v, want port %d alone", s.Name, s.Web, want[s.Name])
		}
	}
}
