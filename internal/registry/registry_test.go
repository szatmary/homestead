package registry

import (
	"net/http"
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
		"a redirect that isn't answered":  {redirect("http://cdn.test" + signed), "example.test: EOF"},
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
