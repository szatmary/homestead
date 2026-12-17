package clustertest

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/services"
	"github.com/szatmary/homestead/internal/servicesctl/servicestest"
)

// servicesPort is the port a machine's services listen on, at its IP, on
// the in-memory network.
const servicesPort = "7444"

// servicesImageTag is the tag of the image a machine's services run from,
// as their Status answers it.
const servicesImageTag = "0123456789abcdef"

// servicesContainer is a machine's services container
// (daemon.ServicesSupervisor), which outlasts the node's restarts, as the
// real one does: it runs the
// real services (services.Serve) in the test, on the in-memory network, at
// its machine's IP, servicesPort, where its daemon calls them, and from
// where they call their daemon, with their data in a folder of the
// machine's, their volume. It counts the calls that make it run, and
// records the removals, as servicestest.Supervisor does, whose token it
// takes.
type servicesContainer struct {
	*servicestest.Supervisor
	net  *network
	node *Node
	http *http.Client // the client of the services' port

	mu      sync.Mutex
	at      string             // where the running services listen; "" while none run
	stopRun context.CancelFunc // ends the running services' run
	done    chan error         // their run's result
}

// newServicesContainer returns n's services container, on net, asked
// nothing yet.
func newServicesContainer(net *network, n *Node) *servicesContainer {
	s := &servicesContainer{Supervisor: servicestest.New(), net: net, node: n}
	s.http = services.PortClient(s.Token(), machineDialer{s})
	return s
}

// machineDialer dials from the address of the machine of a services
// container, as it is at each dial.
type machineDialer struct{ s *servicesContainer }

func (d machineDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d.s.net.dialer(d.s.node.addr).DialContext(ctx, network, addr)
}

// addr is where the services listen: the IP of the node's machine, as it
// last started, at servicesPort.
func (s *servicesContainer) addr() string {
	host, _, err := net.SplitHostPort(s.node.addr)
	if err != nil {
		panic("clustertest: a node's address is host:port, not " + s.node.addr)
	}
	return net.JoinHostPort(host, servicesPort)
}

// volume is the services' data, their container's volume.
func (s *servicesContainer) volume() string { return filepath.Join(s.node.dir, "services-volume") }

// URL is the services' port.
func (s *servicesContainer) URL() string { return "http://" + s.addr() }

// HTTP returns the client of the services' port, as their daemon calls
// them (services.PortClient), from the machine's address.
func (s *servicesContainer) HTTP() *http.Client { return s.http }

// Ensure counts the call, and runs the services, unless they run at the
// machine's address now: ones that run at an address the machine has left
// stop first.
func (s *servicesContainer) Ensure(ctx context.Context) error {
	if err := s.Supervisor.Ensure(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	at := s.addr()
	if s.at == at {
		return nil
	}
	if err := s.stopLocked(); err != nil {
		return err
	}
	certs, err := nodefiles.LoadCerts(s.node.dir)
	if err != nil {
		return fmt.Errorf("clustertest: the services of %s: %w", s.node.Name, err)
	}
	ln, err := s.net.listen(at)
	if err != nil {
		return fmt.Errorf("clustertest: the services of %s: %w", s.node.Name, err)
	}
	run, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	cfg := services.Config{
		DataDir:   s.volume(),
		Token:     s.Token(),
		ImageTag:  servicesImageTag,
		DaemonURL: "https://" + s.node.addr,
		ClusterCA: certs.CA,
		Log:       s.node.logger().With("in", "services"),
	}
	go func() { done <- services.Serve(run, ln, s.net.dialer(at), cfg) }()
	s.at, s.stopRun, s.done = at, stop, done
	return nil
}

// Remove records the removal, stops the services, if they run, and
// deletes their volume, unless keepVolume.
func (s *servicesContainer) Remove(ctx context.Context, keepVolume bool) error {
	if err := s.Supervisor.Remove(ctx, keepVolume); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.stopLocked(); err != nil {
		return err
	}
	if keepVolume {
		return nil
	}
	return os.RemoveAll(s.volume())
}

// stop stops the services, if they run, as the machine shuts down: the
// end of the test.
func (s *servicesContainer) stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopLocked()
}

// stopLocked stops the services, if they run, and returns the error their
// run ended with. s.mu is held.
func (s *servicesContainer) stopLocked() error {
	if s.at == "" {
		return nil
	}
	s.stopRun()
	err := <-s.done
	s.at, s.stopRun, s.done = "", nil, nil
	if err != nil {
		return fmt.Errorf("clustertest: the services of %s stopped with an error: %w", s.node.Name, err)
	}
	return nil
}

var _ daemon.ServicesSupervisor = (*servicesContainer)(nil)
