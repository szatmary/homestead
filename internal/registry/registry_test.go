package registry

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// No error holds the query of a URL, which may be a credential, nor a URL that
// the registry redirected to: the error names the host that was asked.
func TestErrorsHoldNoSignedURL(t *testing.T) {
	const signed = "/signed?sig=sekrit"
	challenge := func(value string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				panic(http.ErrAbortHandler) // no answer
			}
			w.Header().Set("WWW-Authenticate", value)
			w.WriteHeader(http.StatusUnauthorized)
		}
	}
	redirect := func(location string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/signed" {
				panic(http.ErrAbortHandler)
			}
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusTemporaryRedirect)
		}
	}
	for what, c := range map[string]struct {
		registry http.HandlerFunc
		names    string
	}{
		"a redirect that isn't answered":  {redirect("http://cdn.test" + signed), "example.test: no answer"},
		"a redirect to no URL":            {redirect("http://cdn.test/%zz?sig=sekrit"), "example.test: it redirected to no valid URL"},
		"a token's that isn't answered":   {challenge(`Bearer realm="http://auth.test/token?sig=sekrit"`), "http://auth.test/token"},
		"a token's that is no URL":        {challenge(`Bearer realm="http://auth.test/%zz?sig=sekrit"`), "the token realm is not a URL"},
		"a challenge that isn't a bearer": {challenge(`Basic realm="http://auth.test/token?sig=sekrit"`), `"Basic"`},
		"a challenge that names no realm": {challenge(`Bearer service="http://auth.test/token?sig=sekrit"`), "names no realm"},
	} {
		_, err := serve(t, c.registry).Platforms(t.Context(), "example.test/app:1")
		if err == nil || !strings.Contains(err.Error(), c.names) {
			t.Errorf("%s: err = %v, want one that says %q", what, err, c.names)
		}
		if err != nil && (strings.Contains(err.Error(), "sekrit") || strings.Contains(err.Error(), "cdn.test")) {
			t.Errorf("%s: the error gives the URL away: %v", what, err)
		}
	}
}

// timeoutError is a net.Error that timed out.
type timeoutError struct{ error }

func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return false }

// A transport failure reaches the caller as the host asked and a short reason,
// never an IP, a DNS server, a node address or a URL's query; the cause, which
// may hold them, is logged instead.
func TestTransportError(t *testing.T) {
	var log bytes.Buffer
	c := &Client{Log: slog.New(slog.NewTextHandler(&log, nil))}
	for what, tc := range map[string]struct {
		cause *url.Error
		want  string
	}{
		"a name that doesn't resolve": {
			&url.Error{Op: "Get", URL: "https://registry.test/v2/?sig=sekrit", Err: &net.DNSError{Err: "no such host", Name: "registry.test", Server: "10.0.0.1:53", IsNotFound: true}},
			"registry.test: no answer",
		},
		"a dial that is refused": {
			&url.Error{Op: "Get", URL: "https://registry.test/v2/", Err: &net.OpError{Op: "dial", Net: "tcp", Addr: dummyAddr("10.1.2.3:443"), Err: errors.New("connect: connection refused")}},
			"registry.test: no answer",
		},
		"a read that timed out": {
			&url.Error{Op: "Get", URL: "https://registry.test/v2/", Err: timeoutError{context.DeadlineExceeded}},
			"registry.test: timed out",
		},
		"a redirect to no URL": {
			&url.Error{Op: "Get", URL: "https://registry.test/v2/", Err: errors.New("net/http: failed to parse Location header")},
			"registry.test: it redirected to no valid URL",
		},
	} {
		got := c.transportError("registry.test", tc.cause)
		if got.Error() != tc.want {
			t.Errorf("%s: transportError = %q, want %q", what, got, tc.want)
		}
		for _, leak := range []string{"sekrit", "10.0.0.1", "10.1.2.3"} {
			if strings.Contains(got.Error(), leak) {
				t.Errorf("%s: the error gives %q away: %v", what, leak, got)
			}
		}
	}
	if logged := log.String(); !strings.Contains(logged, "10.0.0.1") || !strings.Contains(logged, "10.1.2.3") {
		t.Errorf("the log holds no cause with an address: %q", logged)
	}
}

type dummyAddr string

func (a dummyAddr) Network() string { return "tcp" }
func (a dummyAddr) String() string  { return string(a) }

// Another program's error keeps its words, and the host alone of each URL.
func TestWithoutURLs(t *testing.T) {
	for text, want := range map[string]string{
		`Error: Get "https://cdn.test/a/b?sig=sekrit&x=1": EOF`:                      `Error: Get "cdn.test": EOF`,
		`msg="reading blob: Get \"http://user:sekrit@cdn.test:8443/a?sig=sekrit\""`:  `msg="reading blob: Get \"cdn.test:8443\""`,
		"see https://a.test/x and HTTPS://b.test?sig=sekrit":                         "see a.test and b.test",
		"Error: initializing source docker://registry.test/team/app:1: no such host": "Error: initializing source docker://registry.test/team/app:1: no such host",
	} {
		if got := WithoutURLs(text); got != want {
			t.Errorf("WithoutURLs(%q) = %q, want %q", text, got, want)
		}
	}
}
