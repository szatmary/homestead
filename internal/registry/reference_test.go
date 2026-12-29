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

func TestWithDigest(t *testing.T) {
	const digest = "sha256:ab12"
	for image, want := range map[string]string{
		"docker.io/team/app:1.2":              "docker.io/team/app@" + digest,
		"docker.io/app":                       "docker.io/app@" + digest,
		"localhost:5000/team/app":             "localhost:5000/team/app@" + digest,
		"localhost:5000/app:1.2":              "localhost:5000/app@" + digest,
		"registry.example.com/app@sha256:cd":  "registry.example.com/app@" + digest,
		"registry.example.com/a:1@sha256:cd":  "registry.example.com/a@" + digest,
		"registry.example.com:443/a@sha256:c": "registry.example.com:443/a@" + digest,
	} {
		if got, err := WithDigest(image, digest); err != nil || got != want {
			t.Errorf("WithDigest(%q) = %q, %v; want %q", image, got, err, want)
		}
	}
	for _, c := range [][2]string{{"app:1", digest}, {"docker.io/app:", digest}, {"docker.io/app:1", ""}, {"docker.io/app:1", "1.2"}} {
		if got, err := WithDigest(c[0], c[1]); err == nil {
			t.Errorf("WithDigest(%q, %q) = %q, want an error", c[0], c[1], got)
		}
	}
}
