package daemon

import (
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"

	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/api"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/services"
)

// The loopback port takes pulls with no login, from its machine alone: an
// address off loopback, or one with no port, is refused at start, naming
// it.
func TestNewCoreRefusesARegistryAddrOffLoopback(t *testing.T) {
	for _, addr := range []string{"192.0.2.1:7445", ":7445", "0.0.0.0:7445", "node.test:7445", "127.0.0.1", "127.0.0.1:"} {
		t.Run(addr, func(t *testing.T) {
			cfg := testConfig(t.TempDir(), clock.NewFake(start))
			cfg.RegistryAddr = addr
			if _, err := NewCore(cfg); err == nil || !strings.Contains(err.Error(), "RegistryAddr") || !strings.Contains(err.Error(), addr) {
				t.Fatalf("NewCore = %v, want an error naming Config.RegistryAddr and %q", err, addr)
			}
		})
	}
	for _, addr := range []string{"127.0.0.1:7445", "[::1]:7445", "127.0.0.1:0"} {
		cfg := testConfig(t.TempDir(), clock.NewFake(start))
		cfg.RegistryAddr = addr
		core, err := NewCore(cfg)
		if err != nil {
			t.Fatalf("NewCore with the loopback port at %s = %v", addr, err)
		}
		if err := core.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// registryServices is a node's services as a test serves them: they answer
// the feed of the Synced folders (syncedServices), and their registry
// answers every call 202, naming their node, and keeps it.
type registryServices struct {
	syncedServices
	node string

	mu    sync.Mutex
	heard []heardCall
}

// heardCall is a call the registry heard.
type heardCall struct {
	method, path, query string
	header              http.Header
	length              int64 // its Content-Length, -1 for none
	body                string
}

// serveRegistryServices has registry services, of the node named node,
// answer every call to r's services.
func serveRegistryServices(t *testing.T, r *running, node string) *registryServices {
	t.Helper()
	f := &registryServices{node: node}
	rpc := connect.NewServer()
	pbconnect.RegisterServicesServiceHandler(rpc, &f.syncedServices)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	mux.Handle("/v2/", f)
	servicesOf(r).Serve(t, mux)
	return f
}

func (f *registryServices) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.heard = append(f.heard, heardCall{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, header: r.Header.Clone(), length: r.ContentLength, body: string(body)})
	f.mu.Unlock()
	w.WriteHeader(http.StatusAccepted)
	_, _ = io.WriteString(w, f.node) // a test's client reads it, or fails
}

// calls returns the calls the registry heard, oldest first.
func (f *registryServices) calls() []heardCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.heard)
}

// The daemon's own calls of the registry (registryClient), of any method,
// go from any node to the services in charge of its folder, as its synced
// record names them: with the path, query and body they name, the
// services' token, and no login, though a password is set; and with no
// header of the nodes' that the caller set.
func TestTheDaemonsOwnRegistryCallsReachTheCopyInCharge(t *testing.T) {
	leader, member := settledMembers(t, slog.New(slog.DiscardHandler), slog.New(slog.DiscardHandler))
	nodes := map[uuid.UUID]*running{leader.member(t).ID(): leader, member.member(t).ID(): member}
	heard := map[uuid.UUID]*registryServices{}
	for id, r := range nodes {
		heard[id] = serveRegistryServices(t, r, r.cfg.Hostname)
	}
	svc, err := leader.member(t).Auth()
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SetFirstPassword("correct horse battery"); err != nil {
		t.Fatal(err)
	}
	var owner uuid.UUID
	leader.await(t, "the registry's folder has a copy in charge", func() bool {
		all, err := records.SyncedAll(leader.member(t).Store())
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(all, func(s records.Synced) bool { return s.Name == records.RegistryName })
		if i >= 0 {
			owner = all[i].Owner
		}
		return i >= 0
	})
	member.await(t, "the member knows the registry's copy in charge", func() bool {
		o := member.member(t).registryOwner.Load()
		return o != nil && *o == owner
	})

	for _, r := range []*running{leader, member} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://anywhere.test/v2/team/app/blobs/uploads/?digest=sha256:abc", strings.NewReader("chunk"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(RegistryOriginHeader, originPublic)
		req.Header.Set(api.ForwardedForHeader, "192.0.2.9")
		resp, err := r.member(t).registryClient().Do(req)
		if err != nil {
			t.Fatalf("%s's own call of the registry: %v", r.cfg.Hostname, err)
		}
		body, err := io.ReadAll(resp.Body)
		if closeErr := resp.Body.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusAccepted {
			t.Errorf("%s's own call of the registry = %d %s, want the services' 202", r.cfg.Hostname, resp.StatusCode, body)
		}
	}

	for id, f := range heard {
		calls := f.calls()
		if id != owner {
			if len(calls) != 0 {
				t.Errorf("%s's services, not in charge, heard %d calls of the registry", f.node, len(calls))
			}
			continue
		}
		if len(calls) != 2 {
			t.Fatalf("the services in charge heard %d calls of the registry, want one from each node", len(calls))
		}
		for _, call := range calls {
			if call.method != http.MethodPost || call.path != "/v2/team/app/blobs/uploads/" || call.query != "digest=sha256:abc" || call.body != "chunk" || call.length != int64(len("chunk")) {
				t.Errorf("the services heard %s %s?%s, %d bytes %q; want the call as it was made", call.method, call.path, call.query, call.length, call.body)
			}
			for _, h := range []string{RegistryOriginHeader, api.ForwardedForHeader, "Authorization", services.CallerNodeHeader} {
				if v := call.header.Get(h); v != "" {
					t.Errorf("the services heard %s: %q, want none", h, v)
				}
			}
			if got, want := call.header.Get(services.TokenHeader), servicesOf(nodes[owner]).Token(); got != want {
				t.Errorf("the services heard the token %q, want theirs", got)
			}
		}
	}
}

// A call of the daemon's own while no copy of the registry's folder is in
// charge fails, saying so.
func TestTheDaemonsOwnRegistryCallsNeedACopyInCharge(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	_, err := core.registryClient().Get("http://anywhere.test/v2/")
	if err == nil || !strings.Contains(err.Error(), "no copy of the registry's folder is in charge yet") {
		t.Fatalf("a call of the registry with no copy in charge = %v, want an error saying so", err)
	}
}
