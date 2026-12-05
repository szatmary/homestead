package discovery

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/miekg/dns"
)

// errReached is what recordingNetwork's dials return: the test's proof that
// the dial reached the network beneath the Dialer.
var errReached = errors.New("the test's network was dialed")

// recordingNetwork is the network beneath a Dialer, which records each dial,
// as its network and address, and connects none.
type recordingNetwork struct {
	mu     sync.Mutex
	dialed []string
}

func (n *recordingNetwork) DialContext(_ context.Context, network, addr string) (net.Conn, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.dialed = append(n.dialed, network+" "+addr)
	return nil, errReached
}

// dials returns the dials recorded, joined by commas.
func (n *recordingNetwork) dials() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return strings.Join(n.dialed, ", ")
}

// answerFor plays a host on the local network that holds name, at addr,
// until the test ends: it answers each question for name's address that the
// interface at ip hears on the mDNS group, with addr, as a responder answers
// a one-shot question (RFC 6762 §6.7), by unicast, to the port it came from,
// echoing its ID. ip must be this machine's LAN address (lanOf).
func answerFor(t *testing.T, ip net.IP, name string, addr net.IP) {
	t.Helper()
	iface, err := interfaceOf(ip)
	if err != nil {
		t.Fatal(err)
	}
	group, err := net.ListenMulticastUDP("udp4", iface, mdnsGroup)
	if err != nil {
		t.Fatal(err)
	}
	reply, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, maxPacket)
		for {
			n, from, err := group.ReadFromUDP(buf)
			if err != nil {
				return // the test ended, and closed the socket
			}
			var question dns.Msg
			if question.Unpack(buf[:n]) != nil || question.Response || len(question.Question) != 1 ||
				question.Question[0].Qtype != dns.TypeA || !strings.EqualFold(question.Question[0].Name, dns.Fqdn(name)) {
				continue // another host's mDNS traffic
			}
			answer := new(dns.Msg)
			answer.SetReply(&question)
			answer.Authoritative = true
			answer.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: question.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 120}, A: addr}}
			packet, err := answer.Pack()
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := reply.WriteToUDP(packet, from); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	t.Cleanup(func() {
		if err := errors.Join(group.Close(), reply.Close()); err != nil {
			t.Error(err)
		}
		<-done
	})
}

// A host name in .local is resolved on the local network, by mDNS, and the
// address that a host answers for it with is dialed, at the name's port: the
// address of the host that answers, which is none of this machine's. The
// network beneath is never given the name, which its resolver would ask the
// DNS server for.
func TestDialerResolvesALocalNameByMDNS(t *testing.T) {
	ip, _ := lanOf(t, newMDNS(t))
	name := randomLabel(t, "homestead-test-") + ".local"
	answerFor(t, ip, name, net.IPv4(192, 0, 2, 7))

	n := &recordingNetwork{}
	if _, err := (Dialer{network: n}).DialContext(t.Context(), "tcp", name+":7999"); !errors.Is(err, errReached) {
		t.Fatalf("the dial of %s:7999 = %v, want it to reach the network", name, err)
	}
	if got, want := n.dials(), "tcp 192.0.2.7:7999"; got != want {
		t.Errorf("the network was dialed at %q, want %q, the address that answered for %s", got, want, name)
	}
}

// A host name in .local that no host on the local network answers for is
// never dialed: the dial fails, once the question has waited answerWait,
// naming the name, and saying that no host answered. So it is whatever the
// name's case, and with the root's trailing dot.
func TestDialerSaysNoHostAnsweredForALocalName(t *testing.T) {
	lanOf(t, newMDNS(t))
	label := randomLabel(t, "homestead-test-")
	for _, name := range []string{label + ".local", strings.ToUpper(label) + ".LOCAL."} {
		n := &recordingNetwork{}
		_, err := (Dialer{network: n}).DialContext(t.Context(), "tcp", net.JoinHostPort(name, "7999"))
		const says = "no host on the local network answered for "
		if err == nil || !strings.Contains(err.Error(), says+name) {
			t.Errorf("the dial of %s, which no host answers for = %v, want an error saying %q", name, err, says+name)
		}
		if got := n.dials(); got != "" {
			t.Errorf("the dial of %s, which no host answers for, dialed the network at %q, want nowhere", name, got)
		}
	}
}

// An address whose host is no name in .local is dialed as it is: a name in
// another domain, or in none, and an IP address. So is a UNIX socket's
// path, whatever it holds.
func TestDialerDialsOtherAddressesAsTheyAre(t *testing.T) {
	for _, tc := range []struct{ network, addr string }{
		{"tcp", "node-a.example:7443"},
		{"tcp", "node-a:7443"},
		{"tcp", "node-a.local.example:7443"},
		{"tcp", "192.0.2.7:7443"},
		{"tcp", "[2001:db8::7]:7443"},
		{"unix", "/var/lib/homestead/homestead.sock"},
		{"unix", "/tmp/node-a.local:7443"},
	} {
		n := &recordingNetwork{}
		if _, err := (Dialer{network: n}).DialContext(t.Context(), tc.network, tc.addr); !errors.Is(err, errReached) {
			t.Errorf("the dial of %s %s = %v, want it to reach the network", tc.network, tc.addr, err)
		}
		if got, want := n.dials(), tc.network+" "+tc.addr; got != want {
			t.Errorf("the network was dialed at %q, want %q, as it was given", got, want)
		}
	}
}
