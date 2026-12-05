package discovery

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/brutella/dnssd"
	"github.com/google/uuid"
	"github.com/miekg/dns"
)

// These tests send nothing on the network: they check what mdns makes of
// what dnssd gives it, and refuses before anything is sent.

// memberEntry returns the entry a browse finds for node's announcement at
// 192.0.2.7:7443, in the cluster "fingerprint".
func memberEntry(node uuid.UUID) dnssd.BrowseEntry {
	return dnssd.BrowseEntry{
		Name:   node.String(),
		Type:   Service,
		Domain: domain,
		IPs:    []net.IP{net.ParseIP("fe80::1"), net.ParseIP("192.0.2.7")},
		Port:   7443,
		Text:   map[string]string{txtCluster: "fingerprint", txtNode: node.String()},
	}
}

// bare returns e as a browse finds it before its TXT record: dnssd learns a
// service's address from its probes, which carry none.
func bare(e dnssd.BrowseEntry) dnssd.BrowseEntry {
	e.Text = map[string]string{}
	return e
}

// An entry that a browse finds is a member's announcement only if it
// carries a cluster, a node UUID in canonical form, an IPv4 address and a
// port; it is refused, saying what it lacks, otherwise.
func TestAnnouncementOfABrowseEntry(t *testing.T) {
	node := uuid.New()
	entry := func(change func(e *dnssd.BrowseEntry)) dnssd.BrowseEntry {
		e := memberEntry(node)
		change(&e)
		return e
	}
	got, err := announcementOf(entry(func(*dnssd.BrowseEntry) {}))
	if want := (Announcement{Cluster: "fingerprint", Node: node, Addr: "192.0.2.7:7443"}); err != nil || got != want {
		t.Fatalf("announcementOf = %+v, %v; want %+v", got, err, want)
	}
	for _, tc := range []struct {
		name   string
		change func(e *dnssd.BrowseEntry)
		says   string
	}{
		{"no cluster", func(e *dnssd.BrowseEntry) { delete(e.Text, txtCluster) }, "no cluster"},
		{"no node", func(e *dnssd.BrowseEntry) { delete(e.Text, txtNode) }, "node"},
		{"a node that is no UUID", func(e *dnssd.BrowseEntry) { e.Text[txtNode] = "node-1" }, "not a UUID"},
		{"no IPv4 address", func(e *dnssd.BrowseEntry) { e.IPs = e.IPs[:1] }, "no IPv4 address"},
		{"no port", func(e *dnssd.BrowseEntry) { e.Port = 0 }, "port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := announcementOf(entry(tc.change)); err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("announcementOf = %v, want an error saying %q", err, tc.says)
			}
		})
	}
}

// An announcement is published only at an IPv4 address of this machine,
// with a port; anything else is refused before anything is sent.
func TestAnnounceRefusesAnAddressItCannotPublish(t *testing.T) {
	d := newMDNS(t)
	for _, tc := range []struct {
		addr string
		says string
	}{
		{"node1.test:7443", "not an IPv4 address"},
		{"[2001:db8::1]:7443", "not an IPv4 address"},
		{"192.0.2.1", "host:port"},
		{"192.0.2.1:0", "port"},
		{"192.0.2.1:7443", "no interface of this machine"},
	} {
		t.Run(tc.addr, func(t *testing.T) {
			err := d.Announce(t.Context(), Announcement{Cluster: "fingerprint", Node: uuid.New(), Addr: tc.addr})
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("Announce at %s = %v, want an error saying %q", tc.addr, err, tc.says)
			}
		})
	}
}

// Who holds the cluster's name is asked only from an IPv4 address of this
// machine; any other is refused before anything is sent.
func TestClusterNameHoldersRefusesAnAddressNotThisMachines(t *testing.T) {
	d := newMDNS(t)
	for _, tc := range []struct {
		ip   net.IP
		says string
	}{
		{net.ParseIP("2001:db8::1"), "not an IPv4 address"},
		{net.ParseIP("192.0.2.1"), "no interface of this machine"},
	} {
		if _, err := d.ClusterNameHolders(t.Context(), tc.ip); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("ClusterNameHolders from %s = %v, want an error saying %q", tc.ip, err, tc.says)
		}
	}
}

// A packet answers the question for a host's address with the address
// records, in its answer section, of the name asked for, whatever its case,
// if it is a response to the question. Anything else in it, or a packet that
// is no response to the question, answers it with nothing.
func TestAnswersToAQuestion(t *testing.T) {
	question := new(dns.Msg)
	question.SetQuestion("homestead.local.", dns.TypeA)
	a := func(name, ip string) dns.RR {
		return &dns.A{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 120}, A: net.ParseIP(ip)}
	}
	response := func(change func(m *dns.Msg)) []byte {
		m := new(dns.Msg)
		m.SetReply(question)
		m.Answer = []dns.RR{
			a("homestead.local.", "192.0.2.7"),
			a("Homestead.Local.", "192.0.2.8"),
			a("homestead-2.local.", "192.0.2.9"),
			&dns.AAAA{Hdr: dns.RR_Header{Name: "homestead.local.", Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: 120}, AAAA: net.ParseIP("2001:db8::7")},
		}
		m.Extra = []dns.RR{a("homestead.local.", "192.0.2.10")}
		change(m)
		packet, err := m.Pack()
		if err != nil {
			t.Fatal(err)
		}
		return packet
	}
	for _, tc := range []struct {
		name   string
		packet []byte
		want   string
	}{
		{"an answer", response(func(*dns.Msg) {}), "[192.0.2.7 192.0.2.8]"},
		{"another question's answer", response(func(m *dns.Msg) { m.Id++ }), "[]"},
		{"a query", response(func(m *dns.Msg) { m.Response = false }), "[]"},
		{"no DNS message", []byte("homestead"), "[]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := fmt.Sprint(answersTo(question, tc.packet)); got != tc.want {
				t.Errorf("answersTo = %s, want %s", got, tc.want)
			}
		})
	}
}

// fakeLookup stands in for dnssd.LookupType: its nth call is a browse's nth
// round, which finds the entries of rounds[n], if any, then lasts until its
// context ends.
type fakeLookup struct {
	rounds [][]dnssd.BrowseEntry

	mu    sync.Mutex
	calls int
}

func (f *fakeLookup) lookup(ctx context.Context, service string, add dnssd.AddFunc, _ dnssd.RmvFunc) error {
	f.mu.Lock()
	n := f.calls
	f.calls++
	f.mu.Unlock()
	if service != Service+"."+domain+"." {
		panic("fakeLookup: a browse for " + service)
	}
	if n < len(f.rounds) {
		for _, e := range f.rounds[n] {
			add(e)
		}
	}
	<-ctx.Done()
	return ctx.Err()
}

// called returns how many rounds have begun.
func (f *fakeLookup) called() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// warnings is a slog.Handler that keeps each record at Warn or above, as its
// message followed by its attributes.
type warnings struct {
	mu    sync.Mutex
	lines []string
}

func (w *warnings) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelWarn }
func (w *warnings) WithAttrs([]slog.Attr) slog.Handler           { panic("warnings: WithAttrs is not used") }
func (w *warnings) WithGroup(string) slog.Handler                { panic("warnings: WithGroup is not used") }

func (w *warnings) Handle(_ context.Context, r slog.Record) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	line := r.Message
	r.Attrs(func(a slog.Attr) bool {
		line += " " + a.String()
		return true
	})
	w.lines = append(w.lines, line)
	return nil
}

func (w *warnings) logged() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.lines...)
}

// browseWith runs m's browse with lookup until the test ends, and returns
// what it delivers.
func browseWith(t *testing.T, m mdns, lookup lookupFunc) <-chan Announcement {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	found := make(chan Announcement)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.browse(ctx, lookup, found)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return found
}

// A member that starts while a browse runs is found first from its probe,
// before its TXT record, and dnssd reports each service once: the browse
// asks again settle later, once the member answers, and delivers its whole
// announcement then.
func TestBrowseAsksAgainForAServiceFoundBeforeItsTXTRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := uuid.New()
		l := &fakeLookup{rounds: [][]dnssd.BrowseEntry{{bare(memberEntry(node))}, {memberEntry(node)}}}
		start := time.Now()
		found := browseWith(t, mdns{log: slog.New(slog.DiscardHandler)}, l.lookup)

		got := <-found
		if want := (Announcement{Cluster: "fingerprint", Node: node, Addr: "192.0.2.7:7443"}); got != want {
			t.Fatalf("the browse delivered %+v, want %+v", got, want)
		}
		if waited := time.Since(start); waited != settle {
			t.Errorf("the browse asked again after %v, want settle, %v", waited, settle)
		}
		if n := l.called(); n != 2 {
			t.Errorf("the browse ran %d rounds, want 2", n)
		}
	})
}

// A service that still has no TXT record in its answer to the browse's own
// query has none: it is no member's announcement, which the browse logs at
// Warn, once, and does not ask about again. A member that starts later sets
// off another round, which finds that service again, and says nothing of it.
func TestBrowseIgnoresAServiceThatAnswersWithNoTXTRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		other := bare(memberEntry(uuid.New()))
		node := uuid.New()
		l := &fakeLookup{rounds: [][]dnssd.BrowseEntry{
			{other},
			{other, bare(memberEntry(node))},
			{other, memberEntry(node)},
		}}
		w := &warnings{}
		found := browseWith(t, mdns{log: slog.New(w)}, l.lookup)

		if got := <-found; got.Node != node {
			t.Fatalf("the browse delivered %+v, want the announcement of the member that started, %s", got, node)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if n := l.called(); n != 3 {
			t.Errorf("the browse ran %d rounds in an hour, want 3", n)
		}
		if got := w.logged(); len(got) != 1 || !strings.Contains(got[0], "no member's announcement") {
			t.Errorf("the browse warned %q, want once that the service is no member's announcement", got)
		}
	})
}

// probing is how long a member's responder probes as it starts, with no TXT
// record, before it announces itself: dnssd probes three times, 250 ms apart,
// after up to 250 ms.
const probing = time.Second

// startingMember is a member whose responder starts at start, as a browse's
// lookup sees it.
type startingMember struct {
	entry dnssd.BrowseEntry
	start time.Time
}

// startingLAN is a local network whose members start at times of their own.
// A lookup, a browse's round, finds each member once, as dnssd's does: one
// that has done probing as the round begins answers the round's query with
// its whole announcement; one that probes then, or starts later, is found
// from its next probe, with no TXT record, as it leaves the question at the
// round's start unanswered. Two lookups of dnssd's own found a responder
// that started on a real LAN so (Task 18d).
type startingLAN struct{ members []startingMember } // in the order they start

func (l startingLAN) lookup(ctx context.Context, service string, add dnssd.AddFunc, _ dnssd.RmvFunc) error {
	if service != Service+"."+domain+"." {
		panic("startingLAN: a browse for " + service)
	}
	for _, m := range l.members {
		select {
		case <-time.After(time.Until(m.start)):
		case <-ctx.Done():
			return ctx.Err()
		}
		if time.Since(m.start) < probing {
			add(bare(m.entry))
		} else {
			add(m.entry)
		}
	}
	<-ctx.Done()
	return ctx.Err()
}

// A member that starts late in a round, after the round found another
// service before its TXT record, has as long as the first to announce
// itself: the round ends settle after the last such service it finds. The
// next round does not find the member still probing, with no TXT record
// though it asked, and take it for no member's announcement, as a leader's
// browse did with its joiner in the end-to-end test (Task 21b).
func TestBrowseGivesEachServiceFoundBeforeItsTXTRecordTimeToAnnounce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, late := uuid.New(), uuid.New()
		now := time.Now()
		l := startingLAN{members: []startingMember{
			{memberEntry(first), now},
			{memberEntry(late), now.Add(settle - 100*time.Millisecond)},
		}}
		w := &warnings{}
		found := browseWith(t, mdns{log: slog.New(w)}, l.lookup)

		delivered := map[uuid.UUID]bool{}
		waited := time.After(time.Hour)
	collect:
		for len(delivered) < 2 {
			select {
			case a := <-found:
				delivered[a.Node] = true
			case <-waited:
				break collect
			}
		}
		if !delivered[first] || !delivered[late] {
			t.Errorf("in an hour, the browse delivered the announcements of %v, want both members', %s and %s", delivered, first, late)
		}
		if got := w.logged(); len(got) != 0 {
			t.Errorf("the browse warned %q, want nothing: both services are members' announcements", got)
		}
	})
}

// A lookup that returns before the browse ends, with no error, stops the
// browse, which logs at Error that the lookup returned on its own.
func TestBrowseWhoseLookupReturnsOnItsOwnSaysSo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &warnings{}
		browseWith(t, mdns{log: slog.New(w)}, func(context.Context, string, dnssd.AddFunc, dnssd.RmvFunc) error { return nil })
		synctest.Wait()
		const says = "dnssd's lookup returned before the browse ended, with no error"
		if got := w.logged(); len(got) != 1 || !strings.Contains(got[0], says) {
			t.Errorf("the browse logged %q, want one line saying %q", got, says)
		}
	})
}
