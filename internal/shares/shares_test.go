package shares

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/cloudsoda/go-smb2"
)

func TestCheckName(t *testing.T) {
	for _, ok := range []string{"Media", "Photos 2024", "Fotos – Familie", strings.Repeat("a", 64)} {
		if err := CheckName(ok); err != nil {
			t.Errorf("CheckName(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", strings.Repeat("a", 65), " Media", "Media ", "Me\tdia", "Me\x00dia", "\xff"} {
		if err := CheckName(bad); err == nil {
			t.Errorf("CheckName(%q) = nil, want an error", bad)
		}
	}
}

func TestCheckPath(t *testing.T) {
	for _, ok := range []string{"/", "/srv/media", "/Volumes/Photos 2024", "/" + strings.Repeat("a", 1023)} {
		if err := CheckPath(ok); err != nil {
			t.Errorf("CheckPath(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "srv/media", "/srv/media/", "/srv//media", "/srv/./media", "/srv/../media", "/srv/media ", "/srv/me\tdia", "/\xff", "/" + strings.Repeat("a", 1024)} {
		if err := CheckPath(bad); err == nil {
			t.Errorf("CheckPath(%q) = nil, want an error", bad)
		}
	}
}

func TestCheckMachine(t *testing.T) {
	for _, ok := range []string{"nas.local", "nas", "NAS-1.example", "192.0.2.10", "2001:db8::1"} {
		if err := CheckMachine(ok); err != nil {
			t.Errorf("CheckMachine(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "nas.local.", "-nas", "nas-", "nas..local", "nas_1", "nas:445", "nas/media", strings.Repeat("a", 64) + ".example", strings.Repeat("a.", 127) + "aa"} {
		if err := CheckMachine(bad); err == nil {
			t.Errorf("CheckMachine(%q) = nil, want an error", bad)
		}
	}
}

func TestCheckShare(t *testing.T) {
	for _, ok := range []string{"media", "Photos 2024", "home$", strings.Repeat("é", 80)} {
		if err := CheckShare(ok); err != nil {
			t.Errorf("CheckShare(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", strings.Repeat("a", 81), "media/movies", `media\movies`, "a:b", "a*", "a?", `a"`, "a<", "a>", "a|", "a\nb", " media", "media "} {
		if err := CheckShare(bad); err == nil {
			t.Errorf("CheckShare(%q) = nil, want an error", bad)
		}
	}
}

func TestCheckUser(t *testing.T) {
	for _, ok := range []string{"alice", "Alice Smith", `WORKGROUP\alice`, strings.Repeat("a", 256)} {
		if err := CheckUser(ok); err != nil {
			t.Errorf("CheckUser(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", strings.Repeat("a", 257), "al\nice", "\xff"} {
		if err := CheckUser(bad); err == nil {
			t.Errorf("CheckUser(%q) = nil, want an error", bad)
		}
	}
}

func TestCheckPassword(t *testing.T) {
	for _, ok := range []string{"x", "correct horse battery staple", strings.Repeat("a", 256)} {
		if err := CheckPassword(ok); err != nil {
			t.Errorf("CheckPassword(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", strings.Repeat("a", 257), "\xff"} {
		if err := CheckPassword(bad); err == nil {
			t.Errorf("CheckPassword(%q) = nil, want an error", bad)
		}
	}
}

// failingDialer refuses every dial, as a machine that isn't there.
type failingDialer struct{}

func (failingDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("no route to host")
}

func TestConnectSaysAMachineCantBeReached(t *testing.T) {
	_, err := Connect(t.Context(), failingDialer{}, Login{Machine: "nas.example", Share: "media", User: "alice", Password: "pw"})
	if err == nil || err.Error() != "can't reach nas.example" {
		t.Fatalf("Connect = %v, want \"can't reach nas.example\"", err)
	}
}

// closingDialer dials a listener that closes each connection it accepts, as
// a machine that answers on the port but is no file server.
type closingDialer struct{ addr string }

func (d closingDialer) DialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	var nd net.Dialer
	return nd.DialContext(ctx, network, d.addr)
}

func TestConnectSaysALoginFailedWithItsCause(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	_, err = Connect(t.Context(), closingDialer{addr: l.Addr().String()}, Login{Machine: "nas.example", Share: "media", User: "alice", Password: "pw"})
	if err == nil || !strings.HasPrefix(err.Error(), "can't log in to nas.example: ") {
		t.Fatalf("Connect = %v, want \"can't log in to nas.example: ...\"", err)
	}
}

func TestProblemWords(t *testing.T) {
	status := func(code uint32) error { return &smb2.ResponseError{Code: code} }
	l := Login{Machine: "nas.example", Share: "media"}
	for _, c := range []struct {
		step loginStep
		err  error
		want string
	}{
		{stepLogIn, status(statusLogonFailure), "wrong user or password"},
		{stepLogIn, status(statusAccountDisabled), "the user can't log in"},
		{stepLogIn, status(statusAccountLockedOut), "the user can't log in"},
		{stepLogIn, status(statusPasswordExpired), "the user can't log in"},
		{stepLogIn, status(statusAccountRestriction), "the user can't log in"},
		{stepLogIn, context.DeadlineExceeded, "no answer from nas.example"},
		{stepOpen, status(statusBadNetworkName), "no share named media"},
		{stepOpen, status(statusAccessDenied), "no access to media"},
		{stepOpen, context.DeadlineExceeded, "no answer from nas.example"},
		{stepOpen, status(0xC0000001), "can't open media: response error: {Operation Failed} The requested operation was unsuccessful."},
	} {
		err := problemOf(l, c.step, c.err)
		if err.Error() != c.want {
			t.Errorf("problemOf(step %d, %v) = %q, want %q", c.step, c.err, err, c.want)
		}
		if !errors.Is(err, c.err) {
			t.Errorf("problemOf(step %d, %v) does not wrap its cause", c.step, c.err)
		}
	}
}
