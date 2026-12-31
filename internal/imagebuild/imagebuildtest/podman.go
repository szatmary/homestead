// Package imagebuildtest stands in for podman as imagebuild runs it, in
// the tests of what builds images.
package imagebuildtest

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/szatmary/homestead/internal/podmancmd"
	"github.com/szatmary/homestead/internal/registry"
)

// ExitStatus is the error of a podman that exited with a status other than 0.
type ExitStatus int

func (e ExitStatus) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func (e ExitStatus) ExitCode() int { return int(e) }

// Podman does nothing and succeeds, but where a test sets what a call does.
// It records every call.
type Podman struct {
	Start func(ctx context.Context, c podmancmd.Command) error // the build
	Out   func(w io.Writer) error                              // the copy of /out
	// Kernel is the version of the kernel that the containers run on.
	Kernel string

	mu    sync.Mutex
	calls []string
	src   string
}

func (p *Podman) Run(ctx context.Context, c podmancmd.Command) error {
	line := strings.Join(c.Args, " ")
	p.mu.Lock()
	p.calls = append(p.calls, line)
	p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	switch {
	case strings.HasPrefix(line, "cp - "):
		src, err := io.ReadAll(c.Stdin)
		p.mu.Lock()
		defer p.mu.Unlock()
		p.src = string(src)
		return err
	case strings.HasPrefix(line, "create "):
		fmt.Fprintln(c.Stdout, "0123abcd")
		fmt.Fprintln(c.Stderr, "pulling the builder")
	case strings.HasPrefix(line, "start ") && p.Start != nil:
		return p.Start(ctx, c)
	case strings.HasPrefix(line, "info "):
		fmt.Fprintln(c.Stdout, p.Kernel)
	case strings.HasPrefix(line, "cp homestead-build:") && p.Out != nil:
		return p.Out(c.Stdout)
	}
	return nil
}

// Calls returns the arguments of the calls so far.
func (p *Podman) Calls() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.calls)
}

// Src returns what was last copied in.
func (p *Podman) Src() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.src
}

// Digest is the digest of a blob that holds s.
func Digest(s string) string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(s))) }

// The test image: a configuration, a layer, and the manifest that names them.
const (
	Config = `{"os":"linux"}`
	Layer  = "the layer"
)

var Manifest = fmt.Sprintf(`{"schemaVersion":2,"config":{"digest":%q},"layers":[{"digest":%q}]}`, Digest(Config), Digest(Layer))

// Layout writes the test image to w as podman copies /out.
func Layout(w io.Writer) error { return LayoutOf(w, Manifest, Digest(Manifest)) }

// LayoutOf writes to w a tar of an OCI layout, its blobs before its index:
// the test image's, with manifest, whose index names the image digest.
func LayoutOf(w io.Writer, manifest, digest string) error {
	tw := tar.NewWriter(w)
	tw.WriteHeader(&tar.Header{Name: "out/blobs/sha256", Typeflag: tar.TypeDir, Mode: 0o755})
	file := func(name, content string) {
		tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))})
		io.WriteString(tw, content)
	}
	for _, b := range []string{Config, Layer, manifest} {
		file("out/blobs/sha256/"+strings.TrimPrefix(Digest(b), "sha256:"), b)
	}
	file("out/index.json", fmt.Sprintf(`{"schemaVersion":2,"manifests":[{"mediaType":%q,"digest":%q}]}`, registry.OCIManifest, digest))
	file("out/oci-layout", `{"imageLayoutVersion":"1.0.0"}`)
	return tw.Close()
}
