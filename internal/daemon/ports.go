package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/registry"
)

// The ports the cluster's settings name (records.PortSettings), and how a
// node follows a change of one with no restart: a store holder reads them
// from its store (reloadSettings), a worker from its member list
// (takeMembers).

// setPorts keeps the ports of settings, which has every one, and has what
// listens on one, or calls it, move to a new one.
func (c *Core) setPorts(settings *pb.ClusterSettings) {
	c.gitPort.set(settings.GetGitPort())
	c.pullsPort.set(settings.GetRegistryPort())
	// A list built with none, as a test's, leaves the services' as it is.
	if port := settings.GetServicesPort(); port != 0 && c.servicesPort.Swap(port) != port {
		c.cfg.Services.SetPort(port)
		wake(c.servicesDue)
	}
}

// portSetting is a port this node listens on, as the settings name it: 0
// until they are read, as on a worker before its first member list. due is
// woken when it changes.
type portSetting struct {
	port atomic.Uint32
	due  chan struct{}
}

func newPortSetting() portSetting { return portSetting{due: make(chan struct{}, 1)} }

func (p *portSetting) set(port uint32) {
	if p.port.Swap(port) != port {
		wake(p.due)
	}
}

// portRetry is the pause before a port that didn't open is tried again.
const portRetry = 10 * time.Second

// movingListener listens on a portSetting's port, and moves as it changes.
// The new port is opened before the one before it closes, so that a port
// that doesn't open, as one another program holds, leaves the earlier one
// serving: it is logged, once until its error changes, and tried again every
// portRetry. Connections open outlast a move.
type movingListener struct {
	core    *Core
	setting *portSetting
	// listen opens the port, and serve takes its connections until it is
	// closed: an error of one not closed has the port opened again.
	listen func(port uint32) (net.Listener, error)
	serve  func(ctx context.Context, ln net.Listener) error
	// failed and recovered are what the log says of a port that doesn't
	// open, and of one that does again.
	failed, recovered string

	failures *failurelog.Log[struct{}]
	open     net.Listener
	at       uint32 // the port open takes connections on
	retry    <-chan time.Time
	broken   chan net.Listener
	serving  sync.WaitGroup
}

// move opens the setting's port, unless open takes its connections already.
func (m *movingListener) move(ctx context.Context) {
	m.retry = nil
	want := m.setting.port.Load()
	if want == 0 || (m.open != nil && m.at == want) {
		return
	}
	ln, err := m.listen(want)
	if err != nil {
		m.failures.Failed(struct{}{}, m.failed, err)
		m.retry = m.core.cfg.Clock.After(portRetry)
		return
	}
	m.failures.Recovered(struct{}{}, m.recovered)
	m.close()
	m.open, m.at = ln, want
	m.serving.Go(func() {
		err := m.serve(ctx, ln)
		if ctx.Err() != nil || errors.Is(err, net.ErrClosed) || errors.Is(err, http.ErrServerClosed) {
			return
		}
		m.core.cfg.Log.Error("daemon: a port can't take connections: it is opened again", "addr", ln.Addr().String(), "err", err)
		select {
		case m.broken <- ln:
		case <-ctx.Done():
		}
	})
}

func (m *movingListener) close() {
	if m.open != nil {
		_ = m.open.Close()
		m.open = nil
	}
}

// start opens the port as it is now, before run follows it.
func (m *movingListener) start(ctx context.Context) {
	m.failures = failurelog.New[struct{}](m.core.cfg.Log, slog.LevelError, "")
	m.broken = make(chan net.Listener)
	m.move(ctx)
}

// run follows the setting until ctx ends, then closes the port, and returns
// once serve has returned for every port it opened.
func (m *movingListener) run(ctx context.Context) error {
	defer m.serving.Wait()
	defer m.close()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-m.setting.due:
		case <-m.retry:
		case ln := <-m.broken:
			if ln == m.open {
				m.close()
			}
		}
		m.move(ctx)
	}
}

// pullsListener is the node's loopback port, which serves pulls of the
// cluster's images to its machine alone (registry.go): on the registry-port
// setting's port, of which the account's Podman is told as it opens.
func (c *Core) pullsListener(pulls *http.Server) *movingListener {
	return &movingListener{
		core:    c,
		setting: &c.pullsPort,
		listen: func(port uint32) (net.Listener, error) {
			addr := registry.LoopbackAddr(port)
			ln, err := c.cfg.Listen(addr)
			if err != nil {
				return nil, err
			}
			if err := c.cfg.Engine.PullClusterImagesFrom(addr); err != nil {
				return nil, errors.Join(err, ln.Close())
			}
			return &onceListener{Listener: ln}, nil
		},
		serve:     func(_ context.Context, ln net.Listener) error { return pulls.Serve(ln) },
		failed:    "daemon: image pulls can't be served on their port: it is tried again",
		recovered: "daemon: image pulls are served",
	}
}

// onceListener closes its Listener once, and answers any later Close with
// what that one did: the port moving and the server stopping each close it.
type onceListener struct {
	net.Listener
	once sync.Once
	err  error
}

func (l *onceListener) Close() error {
	l.once.Do(func() { l.err = l.Listener.Close() })
	return l.err
}

// gitListener is git over SSH (gitssh.go), on the git-port setting's port,
// at the host of the node's own port. Each connection is counted in
// connections.
func (c *Core) gitListener(connections *sync.WaitGroup) *movingListener {
	return &movingListener{
		core:    c,
		setting: &c.gitPort,
		listen: func(port uint32) (net.Listener, error) {
			host := ""
			if c.listenIP != nil {
				host = c.listenIP.String()
			}
			return c.cfg.Listen(net.JoinHostPort(host, strconv.FormatUint(uint64(port), 10)))
		},
		serve: func(ctx context.Context, ln net.Listener) error {
			return c.acceptGit(ctx, ln, connections)
		},
		failed:    "daemon: git over SSH can't listen on its port: it is tried again",
		recovered: "daemon: git over SSH listens",
	}
}
