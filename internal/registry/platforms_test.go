package registry

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// serve starts a registry stand-in and returns a client that reaches it over
// plain HTTP, whatever host the image names.
func serve(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Client{HTTP: redirectingClient(srv.Listener), Scheme: "http"}
}

// redirectingClient dials l for every address, so a request to any host
// reaches the test server while the request itself keeps its Host.
func redirectingClient(l net.Listener) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, l.Addr().String())
		},
	}}
}

func writeJSON(w http.ResponseWriter, mediaType string, v any) {
	w.Header().Set("Content-Type", mediaType)
	json.NewEncoder(w).Encode(v)
}

func indexOf(entries ...[3]string) map[string]any {
	var manifests []map[string]any
	for _, e := range entries {
		p := map[string]any{"os": e[0], "architecture": e[1]}
		if e[2] != "" {
			p["variant"] = e[2]
		}
		manifests = append(manifests, map[string]any{"platform": p})
	}
	return map[string]any{"manifests": manifests}
}

func TestPlatformsIndex(t *testing.T) {
	for _, mediaType := range []string{ociIndex, dockerManifestList} {
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, mediaType, indexOf([3]string{"linux", "amd64", ""}, [3]string{"linux", "arm64", "v8"}))
		})
		got, err := c.Platforms(context.Background(), "example.test/app:1")
		if err != nil {
			t.Fatalf("%s: %v", mediaType, err)
		}
		want := []Platform{{"linux", "amd64", ""}, {"linux", "arm64", "v8"}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, want %+v", mediaType, got, want)
		}
	}
}

func TestPlatformsSingleManifest(t *testing.T) {
	for _, mediaType := range []string{ociManifest, dockerManifest} {
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/app/manifests/1":
				writeJSON(w, mediaType, map[string]any{"config": map[string]any{"digest": "sha256:abc123"}})
			case "/v2/app/blobs/sha256:abc123":
				writeJSON(w, "application/octet-stream", map[string]any{"os": "linux", "architecture": "arm", "variant": "v7"})
			default:
				http.NotFound(w, r)
			}
		})
		got, err := c.Platforms(context.Background(), "example.test/app:1")
		if err != nil {
			t.Fatalf("%s: %v", mediaType, err)
		}
		if want := []Platform{{"linux", "arm", "v7"}}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, want %+v", mediaType, got, want)
		}
	}
}

// The configuration blob's media type is not used, so a blob served with no
// Content-Type is read; a manifest's says what it is, so one with no
// Content-Type is refused.
func TestPlatformsContentType(t *testing.T) {
	noContentType := func(w http.ResponseWriter, v any) {
		w.Header()["Content-Type"] = nil // no Content-Type, not even one sniffed
		json.NewEncoder(w).Encode(v)
	}
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/app/manifests/1":
			writeJSON(w, ociManifest, map[string]any{"config": map[string]any{"digest": "sha256:abc123"}})
		case "/v2/app/blobs/sha256:abc123":
			noContentType(w, map[string]any{"os": "linux", "architecture": "arm64"})
		case "/v2/bare/manifests/1":
			noContentType(w, indexOf([3]string{"linux", "amd64", ""}))
		default:
			http.NotFound(w, r)
		}
	})
	got, err := c.Platforms(context.Background(), "example.test/app:1")
	if want := []Platform{{"linux", "arm64", ""}}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("a blob with no Content-Type: got %+v, %v; want %+v", got, err, want)
	}
	if _, err := c.Platforms(context.Background(), "example.test/bare:1"); err == nil || !strings.Contains(err.Error(), "Content-Type") {
		t.Errorf("a manifest with no Content-Type: err = %v, want one naming its Content-Type", err)
	}
}

func TestPlatformsTokenChallenge(t *testing.T) {
	var sawToken bool
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			q := r.URL.Query()
			if q.Get("service") != "reg.test" || q.Get("scope") != "repository:app:pull" {
				t.Errorf("token query = %v", q)
			}
			sawToken = true
			writeJSON(w, "application/json", map[string]string{"token": "sekrit"})
		case "/v2/app/manifests/1":
			if r.Header.Get("Authorization") != "Bearer sekrit" {
				w.Header().Set("WWW-Authenticate", `Bearer realm="http://auth.test/token",service="reg.test",scope="repository:app:pull"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			writeJSON(w, ociIndex, indexOf([3]string{"linux", "amd64", ""}))
		default:
			http.NotFound(w, r)
		}
	})
	got, err := c.Platforms(context.Background(), "example.test/app:1")
	if err != nil {
		t.Fatal(err)
	}
	if !sawToken || !reflect.DeepEqual(got, []Platform{{"linux", "amd64", ""}}) {
		t.Errorf("sawToken=%v got=%+v", sawToken, got)
	}
}

func TestPlatformsTokenAccessTokenField(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			writeJSON(w, "application/json", map[string]string{"access_token": "t2"})
		case r.Header.Get("Authorization") == "Bearer t2":
			writeJSON(w, ociIndex, indexOf([3]string{"linux", "amd64", ""}))
		default:
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://auth.test/token"`)
			w.WriteHeader(http.StatusUnauthorized)
		}
	})
	if _, err := c.Platforms(context.Background(), "example.test/app:1"); err != nil {
		t.Fatal(err)
	}
}

func TestPlatformsTokenWithoutToken(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			writeJSON(w, "application/json", map[string]string{})
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="http://auth.test/token"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	_, err := c.Platforms(context.Background(), "example.test/app:1")
	if err == nil || !strings.Contains(err.Error(), "http://auth.test/token") {
		t.Errorf("err = %v, want one naming the realm", err)
	}
}

func TestPlatformsDockerHub(t *testing.T) {
	var host, path string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		host, path = r.Host, r.URL.Path
		writeJSON(w, ociIndex, indexOf([3]string{"linux", "amd64", ""}))
	})
	if _, err := c.Platforms(context.Background(), "docker.io/library/busybox:1.37"); err != nil {
		t.Fatal(err)
	}
	if host != "registry-1.docker.io" || path != "/v2/library/busybox/manifests/1.37" {
		t.Errorf("requested %s%s", host, path)
	}
}

func TestPlatformsSendsAccept(t *testing.T) {
	var accept string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		accept = r.Header.Get("Accept")
		writeJSON(w, ociIndex, indexOf([3]string{"linux", "amd64", ""}))
	})
	if _, err := c.Platforms(context.Background(), "example.test/app:1"); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{ociIndex, dockerManifestList, ociManifest, dockerManifest} {
		if !strings.Contains(accept, m) {
			t.Errorf("Accept %q lacks %s", accept, m)
		}
	}
}

func TestPlatformsSkipsAttestations(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, ociIndex, indexOf(
			[3]string{"linux", "arm", "v7"},
			[3]string{"unknown", "unknown", ""},
			[3]string{"linux", "amd64", ""},
		))
	})
	got, err := c.Platforms(context.Background(), "example.test/app:1")
	if err != nil {
		t.Fatal(err)
	}
	if want := []Platform{{"linux", "arm", "v7"}, {"linux", "amd64", ""}}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestPlatformsDigest(t *testing.T) {
	digest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	var path string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		writeJSON(w, ociIndex, indexOf([3]string{"linux", "amd64", ""}))
	})
	if _, err := c.Platforms(context.Background(), "example.test/app@"+digest); err != nil {
		t.Fatal(err)
	}
	if path != "/v2/app/manifests/"+digest {
		t.Errorf("path = %s", path)
	}
}

func TestPlatforms404(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	_, err := c.Platforms(context.Background(), "example.test/app:9")
	if err == nil || !strings.HasPrefix(err.Error(), "reading the platforms of example.test/app:9: ") {
		t.Errorf("err = %v, want one that starts by naming the image: its caller names the registry", err)
	}
}

func TestPlatformsUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	client := &Client{HTTP: redirectingClient(srv.Listener), Scheme: "http"}
	srv.Close()
	_, err := client.Platforms(context.Background(), "gone.test:5000/app:1")
	if err == nil || !strings.Contains(err.Error(), "gone.test:5000") {
		t.Errorf("err = %v, want one naming the host", err)
	}
}

func TestPlatformsRefusesOversizedManifest(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ociIndex)
		w.Write([]byte(`{"pad":"` + strings.Repeat("x", maxBody) + `"}`))
	})
	_, err := c.Platforms(context.Background(), "example.test/app:1")
	if err == nil || !strings.Contains(err.Error(), "example.test/app:1") || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("err = %v", err)
	}
}

func TestPlatformsRefusesUnknownMediaType(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, "text/html", map[string]string{})
	})
	_, err := c.Platforms(context.Background(), "example.test/app:1")
	if err == nil || !strings.Contains(err.Error(), "text/html") {
		t.Errorf("err = %v, want one naming the media type", err)
	}
}

func TestPlatformsRefusesIndexWithOnlyAttestations(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, ociIndex, indexOf([3]string{"unknown", "unknown", ""}))
	})
	if _, err := c.Platforms(context.Background(), "example.test/app:1"); err == nil {
		t.Error("want an error for an index with no platforms")
	}
}

func TestCheckReference(t *testing.T) {
	if err := CheckReference("docker.io/library/busybox:1.37"); err != nil {
		t.Error(err)
	}
	for _, image := range []string{"busybox:1.37", "docker.io/", "ghcr.io/o/r:", "ghcr.io/o/r@", "ghcr.io/o/r@sha256:XYZ", "ghcr.io/o/r@../x", "ghcr.io/:1"} {
		err := CheckReference(image)
		if err == nil || !strings.Contains(err.Error(), image) {
			t.Errorf("CheckReference(%q) = %v, want an error naming the image", image, err)
		}
	}
}

func TestPlatformsRefusesBadConfigDigest(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, ociManifest, map[string]any{"config": map[string]any{"digest": "../../etc"}})
	})
	_, err := c.Platforms(context.Background(), "example.test/app:1")
	if err == nil || !strings.Contains(err.Error(), "example.test/app:1") || !strings.Contains(err.Error(), "../../etc") {
		t.Errorf("err = %v", err)
	}
}

func TestPlatformsSkipsEntriesWithoutPlatform(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, ociIndex, indexOf([3]string{"", "", ""}, [3]string{"linux", "", ""}, [3]string{"linux", "amd64", ""}))
	})
	got, err := c.Platforms(context.Background(), "example.test/app:1")
	if err != nil || !reflect.DeepEqual(got, []Platform{{"linux", "amd64", ""}}) {
		t.Errorf("got %+v, %v", got, err)
	}
	c = serve(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, ociIndex, indexOf([3]string{"", "", ""}))
	})
	if _, err := c.Platforms(context.Background(), "example.test/app:1"); err == nil {
		t.Error("want an error for an index of only empty platforms")
	}
}

func TestPlatformsRefusesEmptyScheme(t *testing.T) {
	_, err := (&Client{HTTP: http.DefaultClient}).Platforms(context.Background(), "example.test/app:1")
	if err == nil || !strings.Contains(err.Error(), "Scheme") {
		t.Errorf("err = %v", err)
	}
}

func TestPlatformsUnauthorizedAfterToken(t *testing.T) {
	var tokens int
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokens++
			writeJSON(w, "application/json", map[string]string{"token": "t"})
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="http://auth.test/token"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	_, err := c.Platforms(context.Background(), "example.test/app:1")
	if err == nil || !strings.Contains(err.Error(), "401") || tokens != 1 {
		t.Errorf("err = %v, token requests = %d", err, tokens)
	}
}

func TestPlatformsCancelledContext(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, ociIndex, indexOf([3]string{"linux", "amd64", ""}))
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Platforms(ctx, "example.test/app:1"); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestPlatformsRefusesOversizedBlobAndToken(t *testing.T) {
	big := `{"pad":"` + strings.Repeat("x", maxBody) + `"}`
	blob := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/blobs/") {
			w.Write([]byte(big))
			return
		}
		writeJSON(w, ociManifest, map[string]any{"config": map[string]any{"digest": "sha256:abc123"}})
	})
	if _, err := blob.Platforms(context.Background(), "example.test/app:1"); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("blob: err = %v", err)
	}
	token := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Write([]byte(big))
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="http://auth.test/token"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	if _, err := token.Platforms(context.Background(), "example.test/app:1"); err == nil || !strings.Contains(err.Error(), "http://auth.test/token") || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("token: err = %v", err)
	}
}

func TestPlatformsBlobCarriesToken(t *testing.T) {
	var blobAuth string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			writeJSON(w, "application/json", map[string]string{"token": "tk"})
		case r.Header.Get("Authorization") != "Bearer tk":
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://auth.test/token"`)
			w.WriteHeader(http.StatusUnauthorized)
		case strings.Contains(r.URL.Path, "/blobs/"):
			blobAuth = r.Header.Get("Authorization")
			writeJSON(w, "application/octet-stream", map[string]string{"os": "linux", "architecture": "amd64"})
		default:
			writeJSON(w, ociManifest, map[string]any{"config": map[string]any{"digest": "sha256:abc123"}})
		}
	})
	if _, err := c.Platforms(context.Background(), "example.test/app:1"); err != nil {
		t.Fatal(err)
	}
	if blobAuth != "Bearer tk" {
		t.Errorf("blob Authorization = %q", blobAuth)
	}
}
