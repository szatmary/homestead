package clustertest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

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

// servicesVersion is the build of a machine's services, as their Status
// answers it.
const servicesVersion = "v0.0.0-20261201090000-0123456789ab"

// podmanStopTimeout is how long podman waits for the services to end, as
// it stops their container to replace or remove it, before it kills them:
// the stop timeout the supervisor gives it (servicesctl). A removal that
// deletes their data kills them at once.
const podmanStopTimeout = 120 * time.Second

// servicesContainer is a machine's services container
// (daemon.ServicesSupervisor), which outlasts the node's restarts, as the
// real one does: it runs the
// real services (services.Serve) in the test, on the in-memory network, at
// its machine's IP, servicesPort, where its daemon calls them, and from
// where they call their daemon, with their data in a folder of the
// machine's, their volume. It counts the calls that make it run, and
// records the removals, as servicestest.Supervisor does, whose token it
// takes. A test may break it (breakDown).
type servicesContainer struct {
	*servicestest.Supervisor
	net  *network
	node *Node
	http *http.Client // the client of the services' port

	mu      sync.Mutex
	broken  bool               // the services can't run (breakDown)
	at      string             // where the running services listen; "" while none run
	stopRun context.CancelFunc // ends the running services' run
	done    chan error         // their run's result
	// killed holds the results of the runs that didn't end within
	// podmanStopTimeout as they were stopped (stopLocked), which stop
	// waits for.
	killed []chan error
	// running counts the runs of the services under way: started, and not
	// yet ended, killed ones included.
	running atomic.Int32
	// deleting holds the results of the deletions of the volume under way
	// (Remove), which Ensure and stop wait for.
	deleting []chan error
	// goingAtDeletion is how many runs of the services were under way as
	// their volume was last deleted (Remove).
	goingAtDeletion atomic.Int32
}

// newServicesContainer returns n's services container, on net, asked
// nothing yet.
func newServicesContainer(net *network, n *Node) *servicesContainer {
	s := &servicesContainer{Supervisor: servicestest.New(), net: net, node: n}
	s.http = s.PortClient(machineDialer{s})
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
func (s *servicesContainer) URL() string { return "https://" + s.addr() }

// HTTP returns the client of the services' port, as their daemon calls
// them (services.PortClient), from the machine's address.
func (s *servicesContainer) HTTP() *http.Client { return s.http }

// Ensure counts the call, and runs the services, with their volume, made
// if it is missing, unless they run at the machine's address now: ones that
// run at an address the machine has left stop first. Once broken
// (breakDown), it fails.
func (s *servicesContainer) Ensure(ctx context.Context) error {
	if err := s.Supervisor.Ensure(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken {
		return fmt.Errorf("clustertest: the services of %s can't run: the test broke them", s.node.Name)
	}
	at := s.addr()
	if s.at == at {
		return nil
	}
	if err := s.stopLocked(podmanStopTimeout); err != nil {
		return err
	}
	if err := s.deletedLocked(); err != nil {
		return err
	}
	certs, err := nodefiles.LoadCerts(s.node.dir)
	if err != nil {
		return fmt.Errorf("clustertest: the services of %s: %w", s.node.Name, err)
	}
	// podman run makes the container's named volume, if it is missing.
	if err := os.MkdirAll(s.volume(), 0o700); err != nil {
		return fmt.Errorf("clustertest: the services' volume of %s: %w", s.node.Name, err)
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
		TLS:       s.TLS(),
		ImageTag:  servicesImageTag,
		Version:   servicesVersion,
		DaemonURL: "https://" + s.node.addr,
		ClusterCA: certs.CA,
		Log:       s.node.logger().With("in", "services"),
	}
	s.running.Add(1)
	go func() {
		err := services.Serve(run, ln, s.net.dialer(at), cfg)
		s.running.Add(-1)
		done <- err
	}()
	s.at, s.stopRun, s.done = at, stop, done
	return nil
}

// breakDown stops the services, if they run, and has each Ensure fail
// from now on, as on a machine whose services container can't start
// again: the node runs on, connected, but its services don't answer.
func (s *servicesContainer) breakDown() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.broken = true
	return s.stopLocked(podmanStopTimeout)
}

// Remove records the removal, and stops the services, if they run, as
// podman does (podmanStopTimeout); unless keepVolume: then it kills them
// at once, and deletes their volume once every run of theirs has ended, as
// podman's kill ends them before its volume rm. A goroutine can't be
// killed, and its end may wait on the bubble's timers, which a test that
// spins holds still (TestLeaderLeaveHoldsItsRoleThroughTheHandoff): so the
// deletion goes on after Remove returns, and Ensure and stop wait for it.
func (s *servicesContainer) Remove(ctx context.Context, keepVolume bool) error {
	if err := s.Supervisor.Remove(ctx, keepVolume); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if keepVolume {
		return s.stopLocked(podmanStopTimeout)
	}
	if err := s.stopLocked(0); err != nil {
		return err
	}
	killed := s.killed
	s.killed = nil
	deleted := make(chan error, 1)
	s.deleting = append(s.deleting, deleted)
	go func() {
		var errs []error
		for _, done := range killed {
			errs = append(errs, s.ended(<-done))
		}
		s.goingAtDeletion.Store(s.running.Load())
		deleted <- errors.Join(append(errs, os.RemoveAll(s.volume()))...)
	}()
	return nil
}

// deleted waits for the deletions of the volume under way, and returns
// their errors.
func (s *servicesContainer) deleted() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deletedLocked()
}

// deletedLocked waits for the deletions of the volume under way, and
// returns their errors. s.mu is held.
func (s *servicesContainer) deletedLocked() error {
	var errs []error
	for _, deleted := range s.deleting {
		errs = append(errs, <-deleted)
	}
	s.deleting = nil
	return errors.Join(errs...)
}

// runsAtDeletion returns how many runs of the services were under way as
// their volume was last deleted.
func (s *servicesContainer) runsAtDeletion() int { return int(s.goingAtDeletion.Load()) }

// stop stops the services, if they run, as the machine shuts down at the
// end of the test, and waits for every run of theirs to end, those killed
// included, and for the deletions of their volume under way.
func (s *servicesContainer) stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.at != "" {
		s.stopRun()
		s.killed = append(s.killed, s.done)
		s.at, s.stopRun, s.done = "", nil, nil
	}
	var errs []error
	for _, done := range s.killed {
		errs = append(errs, s.ended(<-done))
	}
	s.killed = nil
	return errors.Join(append(errs, s.deletedLocked())...)
}

// stopLocked stops the services, if they run, as podman does: it waits for
// their run to end for wait of the node's clock at most, and returns the
// error it ended with; one that doesn't end by then is killed, and runs on
// in the test, apart from the machine, until stop. A wait of 0 kills them
// at once. A test that moves the node's clock alone, while the bubble's
// time stands still, so sees the services end, as the services' own end
// waits by the bubble's time (http.Server.Shutdown). s.mu is held.
func (s *servicesContainer) stopLocked(wait time.Duration) error {
	if s.at == "" {
		return nil
	}
	s.stopRun()
	done := s.done
	s.at, s.stopRun, s.done = "", nil, nil
	if wait == 0 {
		s.killed = append(s.killed, done)
		return nil
	}
	select {
	case err := <-done:
		return s.ended(err)
	case <-s.node.clock.After(wait):
		s.killed = append(s.killed, done)
		return nil
	}
}

// ended returns the error of the services whose run ended with err.
func (s *servicesContainer) ended(err error) error {
	if err != nil {
		return fmt.Errorf("clustertest: the services of %s stopped with an error: %w", s.node.Name, err)
	}
	return nil
}

var _ daemon.ServicesSupervisor = (*servicesContainer)(nil)
