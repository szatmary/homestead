package dnssd

import (
	"context"
	"net"
	"runtime"
	"testing"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/net/ipv4"
)

// A reader ends with its context and its connection: when it holds a message
// nobody will take, and when the context ran out of time instead of being
// cancelled.
func TestReadersEnd(t *testing.T) {
	for name, send := range map[string]bool{"holding a message": true, "deadline": false} {
		t.Run(name, func(t *testing.T) {
			u, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			p := ipv4.NewPacketConn(u)
			if err := p.SetControlMessage(ipv4.FlagInterface, true); err != nil {
				t.Fatal(err)
			}
			c := &mdnsConn{ipv4: p, ch: make(chan *Request), closed: make(chan struct{})}
			before := runtime.NumGoroutine()
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			c.Read(ctx)
			if send {
				m := new(dns.Msg)
				m.SetQuestion("x.local.", dns.TypeA)
				b, err := m.Pack()
				if err != nil {
					t.Fatal(err)
				}
				s, err := net.Dial("udp4", u.LocalAddr().String())
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if _, err := s.Write(b); err != nil {
					t.Fatal(err)
				}
				time.Sleep(20 * time.Millisecond)
				cancel()
				// The next consumer on the connection still gets it.
				select {
				case <-c.ch:
				case <-time.After(time.Second):
					t.Fatal("the message was dropped")
				}
				if _, err := s.Write(b); err != nil {
					t.Fatal(err)
				}
				time.Sleep(20 * time.Millisecond)
				c.Read(context.Background())
				time.Sleep(20 * time.Millisecond)
			} else {
				<-ctx.Done()
			}
			c.close()
			for end := time.Now().Add(time.Second); runtime.NumGoroutine() > before; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("%d goroutines, %d before the reader started", runtime.NumGoroutine(), before)
				}
			}
		})
	}
}
