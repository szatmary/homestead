package registry

import "testing"

func TestHost(t *testing.T) {
	for image, want := range map[string]string{
		"docker.io/library/x":   "docker.io",
		"localhost:5000/x":      "localhost:5000",
		"ghcr.io/o/r:1@sha256:": "ghcr.io",
	} {
		if got := Host(image); got != want {
			t.Errorf("Host(%q) = %q, want %q", image, got, want)
		}
	}
}

func TestParseReference(t *testing.T) {
	digest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	cases := []struct {
		image string
		want  reference
	}{
		{"docker.io/library/busybox:1.37", reference{"registry-1.docker.io", "library/busybox", "1.37"}},
		{"docker.io/busybox:1.37", reference{"registry-1.docker.io", "library/busybox", "1.37"}},
		{"docker.io/o/r", reference{"registry-1.docker.io", "o/r", "latest"}},
		{"localhost:5000/x", reference{"localhost:5000", "x", "latest"}},
		{"localhost:5000/x:2", reference{"localhost:5000", "x", "2"}},
		{"ghcr.io/o/r/s:t", reference{"ghcr.io", "o/r/s", "t"}},
		{"ghcr.io/o/r@" + digest, reference{"ghcr.io", "o/r", digest}},
		{"ghcr.io/o/r:t@" + digest, reference{"ghcr.io", "o/r", digest}},
	}
	for _, c := range cases {
		got, err := parseReference(c.image)
		if err != nil || got != c.want {
			t.Errorf("parseReference(%q) = %+v, %v; want %+v", c.image, got, err, c.want)
		}
	}
}

func TestParseReferenceRefusesMissingRegistry(t *testing.T) {
	for _, image := range []string{"busybox:1.37", "library/busybox", "", "docker.io", "docker.io/"} {
		if _, err := parseReference(image); err == nil {
			t.Errorf("parseReference(%q) succeeded, want an error", image)
		}
	}
}
