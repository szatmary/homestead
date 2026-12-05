package discovery

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/brutella/dnssd"
	"github.com/google/uuid"
)

// These tests send and receive real multicast on this machine's LAN
// interface, the one the daemon itself would announce on (LANAddress), so
// they run alike on any machine that has one. Each announces names of its
// own, random, so that nothing else on the network claims them, and never
// ClusterName, which a cluster on the same network may hold.

// patience bounds a wait for the network: mDNS probes for about a second
// before it announces.
const patience = 30 * time.Second

// lanOf returns d's LAN address, and the name of the interface that holds
// it, which the test logs. It skips the test, saying why, if no interface
// of this machine has the multicast flag, since mDNS cannot run here.
func lanOf(t *testing.T, d Discoverer) (net.IP, string) {
	t.Helper()
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(ifaces, func(i net.Interface) bool { return i.Flags&net.FlagMulticast != 0 }) {
		t.Skip("no network interface of this machine has the multicast flag: mDNS cannot run here")
	}
	ip, err := d.LANAddress()
	if err != nil {
		t.Fatal(err)
	}
	iface, err := interfaceOf(ip)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("the LAN address is %s, on interface %s", ip, iface.Name)
	return ip, iface.Name
}

// newMDNS returns NewMDNS's Discoverer. It logs nothing: dnssd's goroutines
// may log after the test has ended, which the test log refuses.
func newMDNS(t *testing.T) Discoverer {
	t.Helper()
	d, err := NewMDNS(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// randomLabel returns prefix and eight random hex digits.
func randomLabel(t *testing.T, prefix string) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return prefix + hex.EncodeToString(b)
}

// testAnnouncement returns an announcement of a new node, in a cluster of
// its own, at ip. No node listens at its port: browsing only reports it.
func testAnnouncement(t *testing.T, ip net.IP) Announcement {
	t.Helper()
	return Announcement{Cluster: randomLabel(t, "test-cluster-"), Node: uuid.New(), Addr: net.JoinHostPort(ip.String(), "7999")}
}

// announcing runs d.Announce(ctx, a) and returns what it returns.
func announcing(ctx context.Context, d Discoverer, a Announcement) <-chan error {
	announced := make(chan error, 1)
	go func() { announced <- d.Announce(ctx, a) }()
	return announced
}

// browsing starts a browse with d that lasts at most patience, and returns
// its channel and its end.
func browsing(t *testing.T, d Discoverer) (<-chan Announcement, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	found, err := d.Browse(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	return found, cancel
}

// await waits until found delivers want, which must be found as it was
// announced, while announced, its announcement, runs; then it ends the
// browse, end, and waits for its channel to close.
func await(t *testing.T, found <-chan Announcement, end context.CancelFunc, want Announcement, announced <-chan error) {
	t.Helper()
	defer func() {
		end()
		for range found {
		}
	}()
	for {
		select {
		case a, ok := <-found:
			if !ok {
				t.Fatalf("the browse ended before it found %v", want)
			}
			if a.Node != want.Node {
				continue
			}
			if a != want {
				t.Fatalf("the browse found %+v, want %+v", a, want)
			}
			return
		case err := <-announced:
			t.Fatalf("Announce returned %v while its context was live", err)
		}
	}
}

// stopAnnouncing ends an announcement, stop, and checks that it returned
// nil, as it does once its context ends.
func stopAnnouncing(t *testing.T, stop context.CancelFunc, announced <-chan error) {
	t.Helper()
	stop()
	if err := <-announced; err != nil {
		t.Errorf("Announce = %v once its context ended, want nil", err)
	}
}

// A node's announcement, sent with real multicast after a browse on the
// same machine began, is found by it, as it was announced.
func TestMDNSAnnounceBrowseRoundTrip(t *testing.T) {
	d := newMDNS(t)
	ip, _ := lanOf(t, d)
	want := testAnnouncement(t, ip)

	found, end := browsing(t, d)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	announced := announcing(ctx, d, want)
	await(t, found, end, want, announced)
	stopAnnouncing(t, stop, announced)
}

// A browse finds an announcement that was made before it began: its query
// is answered.
func TestMDNSBrowseFindsAnEarlierAnnouncement(t *testing.T) {
	d := newMDNS(t)
	ip, _ := lanOf(t, d)
	want := testAnnouncement(t, ip)

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	announced := announcing(ctx, d, want)
	found, end := browsing(t, d) // this browse waits until it is announced
	await(t, found, end, want, announced)
	found, end = browsing(t, d)
	await(t, found, end, want, announced)
	stopAnnouncing(t, stop, announced)
}

// A host's name, published as the host of a carrier service, as
// AnnounceClusterName publishes ClusterName, is found with the address it
// was published at.
func TestMDNSAnnouncesAHostThroughACarrier(t *testing.T) {
	d := newMDNS(t).(mdns)
	ip, iface := lanOf(t, d)
	host := randomLabel(t, "homestead-test-")

	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	announced := make(chan error, 1)
	go func() { announced <- d.announceHost(ctx, host, ip) }()

	entries := make(chan dnssd.BrowseEntry)
	browsed := make(chan error, 1)
	go func() {
		browsed <- dnssd.LookupType(ctx, carrierType+".local.", func(e dnssd.BrowseEntry) {
			select {
			case entries <- e:
			case <-ctx.Done():
			}
		}, func(dnssd.BrowseEntry) {})
	}()
	for got := false; !got; {
		select {
		case e := <-entries:
			if e.Host != host {
				continue
			}
			if e.Name != host || e.IfaceName != iface || !slices.ContainsFunc(e.IPs, ip.Equal) {
				t.Fatalf("the carrier of %s is %q on %s at %v, want %q on %s at %s", host, e.Name, e.IfaceName, e.IPs, host, iface, ip)
			}
			got = true
		case err := <-announced:
			t.Fatalf("announceHost returned %v while its context was live", err)
		case <-ctx.Done():
			t.Fatalf("no carrier of %s was found within %v", host, patience)
		}
	}
	cancel()
	if err := <-announced; err != nil {
		t.Errorf("announceHost = %v once its context ended, want nil", err)
	}
	<-browsed
}

// A question for a host's name, as ClusterNameHolders asks for ClusterName,
// finds the address the host is published at, through a carrier, while it
// is: this machine's own claim answers it. A name that nothing publishes has
// no holder, and neither has the host once its publication ends.
func TestMDNSFindsWhoHoldsAHost(t *testing.T) {
	d := newMDNS(t).(mdns)
	ip, _ := lanOf(t, d)
	host := randomLabel(t, "homestead-test-")
	if got, err := d.holdersOf(t.Context(), randomLabel(t, "homestead-test-"), ip); err != nil || len(got) != 0 {
		t.Fatalf("the holders of a name nothing publishes are %v, %v; want none", got, err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	announced := make(chan error, 1)
	go func() { announced <- d.announceHost(ctx, host, ip) }()
	// The publication probes for the name for about a second before it
	// answers for it.
	var got []net.IP
	for !slices.ContainsFunc(got, ip.Equal) {
		var err error
		if got, err = d.holdersOf(ctx, host, ip); err != nil {
			t.Fatalf("holdersOf %s = %v while it is published", host, err)
		}
		select {
		case err := <-announced:
			t.Fatalf("announceHost returned %v while its context was live", err)
		default:
		}
	}
	if len(got) != 1 {
		t.Errorf("the holders of %s are %v, want only this machine, %s", host, got, ip)
	}

	cancel()
	if err := <-announced; err != nil {
		t.Errorf("announceHost = %v once its context ended, want nil", err)
	}
	if got, err := d.holdersOf(t.Context(), host, ip); err != nil || len(got) != 0 {
		t.Errorf("the holders of %s once its publication ended are %v, %v; want none", host, got, err)
	}
}
