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

// always answers each question with addr.
func always(addr net.IP) func(int) net.IP { return func(int) net.IP { return addr } }

// respond plays a host on the local network that holds name, until the test
// ends: it hears each question for name's address that the interface at ip
// hears on the mDNS group, and answers the nth, counted from 1, with the
// address that reply returns for n, or not at all if it returns nil, as a
// responder answers a one-shot question (RFC 6762 §6.7), by unicast, to the
// port it came from, echoing its ID. It returns how many questions it has
// heard. ip must be this machine's LAN address (lanOf).
func respond(t *testing.T, ip net.IP, name string, reply func(n int) net.IP) (heard func() int) {
	t.Helper()
	var mu sync.Mutex
	var questions int
	iface, err := interfaceOf(ip)
	if err != nil {
		t.Fatal(err)
	}
	group, err := net.ListenMulticastUDP("udp4", iface, mdnsGroup)
	if err != nil {
		t.Fatal(err)
	}
	unicast, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip})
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
			mu.Lock()
			questions++
			addr := reply(questions)
			mu.Unlock()
			if addr == nil {
				continue // this question goes unanswered, as one lost on Wi-Fi does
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
			if _, err := unicast.WriteToUDP(packet, from); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	t.Cleanup(func() {
		if err := errors.Join(group.Close(), unicast.Close()); err != nil {
			t.Error(err)
		}
		<-done
	})
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return questions
	}
}

// A host name in .local is resolved on the local network, by mDNS, and the
// address that a host answers for it with is dialed, at the name's port: the
// address of the host that answers, which is none of this machine's. The
// network beneath is never given the name, which its resolver would ask the
// DNS server for.
func TestDialerResolvesALocalNameByMDNS(t *testing.T) {
	ip, _ := lanOf(t, newMDNS(t))
	name := randomLabel(t, "homestead-test-") + ".local"
	respond(t, ip, name, always(net.IPv4(192, 0, 2, 7)))

	n := &recordingNetwork{}
	if _, err := (Dialer{network: n}).DialContext(t.Context(), "tcp", name+":7999"); !errors.Is(err, errReached) {
		t.Fatalf("the dial of %s:7999 = %v, want it to reach the network", name, err)
	}
	if got, want := n.dials(), "tcp 192.0.2.7:7999"; got != want {
		t.Errorf("the network was dialed at %q, want %q, the address that answered for %s", got, want, name)
	}
}

// A question that goes unanswered, as multicast lost on Wi-Fi does, is asked
// again: a host that answers only the second question for a .local name is
// dialed at the address it answers with, once it has heard two.
func TestDialerAsksAgainWhenAQuestionGoesUnanswered(t *testing.T) {
	ip, _ := lanOf(t, newMDNS(t))
	name := randomLabel(t, "homestead-test-") + ".local"
	heard := respond(t, ip, name, func(n int) net.IP {
		if n == 1 {
			return nil
		}
		return net.IPv4(192, 0, 2, 8)
	})

	n := &recordingNetwork{}
	if _, err := (Dialer{network: n}).DialContext(t.Context(), "tcp", name+":7999"); !errors.Is(err, errReached) {
		t.Fatalf("the dial of %s:7999, whose host answers only the second question = %v, want it to reach the network", name, err)
	}
	if got, want := n.dials(), "tcp 192.0.2.8:7999"; got != want {
		t.Errorf("the network was dialed at %q, want %q, the address that answered the second question for %s", got, want, name)
	}
	if got := heard(); got != 2 {
		t.Errorf("the host heard %d questions for %s, want 2: the one it ignored, and the one it answered", got, name)
	}
}

// A host name in .local that no host on the local network answers for is
// never dialed: the dial fails, once it has asked 3 questions, each waiting
// answerWait, naming the name, saying that no host answered, and how many
// questions went unanswered. So it is whatever the name's case, and with the
// root's trailing dot.
func TestDialerSaysNoHostAnsweredForALocalName(t *testing.T) {
	ip, _ := lanOf(t, newMDNS(t))
	for _, name := range []string{
		randomLabel(t, "homestead-test-") + ".local",
		strings.ToUpper(randomLabel(t, "homestead-test-")) + ".LOCAL.",
	} {
		heard := respond(t, ip, name, func(int) net.IP { return nil })
		n := &recordingNetwork{}
		_, err := (Dialer{network: n}).DialContext(t.Context(), "tcp", net.JoinHostPort(name, "7999"))
		const says, unanswered = "no host on the local network answered for ", "3 questions"
		if err == nil || !strings.Contains(err.Error(), says+name) || !strings.Contains(err.Error(), unanswered) {
			t.Errorf("the dial of %s, which no host answers for = %v, want an error saying %q, and %q", name, err, says+name, unanswered)
		}
		if got := n.dials(); got != "" {
			t.Errorf("the dial of %s, which no host answers for, dialed the network at %q, want nowhere", name, got)
		}
		if got := heard(); got != 3 {
			t.Errorf("the dial of %s, which no host answers for, asked %d questions, want 3", name, got)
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
