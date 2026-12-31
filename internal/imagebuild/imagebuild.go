// Package imagebuild builds container images on this node: Buildah builds
// the folder it is sent in a container made for that build alone, and the
// daemon puts the image in the cluster's registry (push.go). A build runs
// arbitrary commands, so its container is given no secret, no folder of the
// node's and no login: the folder is copied in, and the image copied out.
package imagebuild

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"runtime"
	"time"

	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/podmancmd"
)

const (
	// BuilderImage is Buildah's own image, for each CPU type: the digest of
	// the tag v1.46.1-immutable. Buildah's other tags move to a new build
	// every few days, and quay.io deletes the build that no tag names.
	BuilderImage = "quay.io/buildah/stable@sha256:12132e724a8a5c7e6970c3fced03f3db6c8077d9afa08803df274df4cf3de846"
	// containerName names the container of the node's one build.
	containerName = "homestead-build"
	// srcDir is where the folder to build is copied in the container: a
	// folder that the builder's image has, empty, as podman copies into no
	// other.
	srcDir = "/srv"
	// outDir is where the build writes the image, as an OCI layout.
	outDir = "/out"
	// removeTimeout bounds the removal of the container, so that a podman
	// that hangs doesn't hold the node's builds. The many files of a large
	// build take minutes to delete from an SD card.
	removeTimeout = 10 * time.Minute
)

// Request is what to build: the image's repository and tag in the cluster's
// registry, and its platform, as linux/arm64, which need not be this node's.
type Request struct{ Repository, Tag, Platform string }

// onePlatform matches one Linux platform: Buildah takes a list of them too,
// and would write an image for each.
var onePlatform = regexp.MustCompile(`^linux/[a-z0-9]+$`)

// check returns an error unless r names one image.
func (r Request) check() error {
	if err := ociregistry.CheckName(r.Repository); err != nil {
		return err
	}
	if err := ociregistry.CheckTag(r.Tag); err != nil {
		return err
	}
	if !onePlatform.MatchString(r.Platform) {
		return fmt.Errorf("%q is no Linux platform", r.Platform)
	}
	return nil
}

// Builder builds images on this node, one at a time.
type Builder struct {
	podman   podmancmd.Runner
	registry *http.Client
	log      *slog.Logger
	building chan struct{} // holds a value while a build runs
}

// New returns a Builder that runs podman, and puts the images in the
// cluster's registry through registry, which reaches it at
// registry.ClusterHost and needs no login. It logs the removals that fail.
func New(podman podmancmd.Runner, registry *http.Client, log *slog.Logger) *Builder {
	return &Builder{podman: podman, registry: registry, log: log, building: make(chan struct{}, 1)}
}

// Build builds the folder whose tar archive src is, puts the image in the
// registry under req's name and tag, and returns its digest. It waits for
// any other build of b to end first. The output of the build, which says
// why one fails (FailedError), goes to log as it comes. Once ctx ends, so
// does the build.
//
// Whatever comes of it, its container is removed before Build returns. A
// removal that fails changes nothing of the build's outcome: it is logged,
// and the next build tries again.
//
// A Write to log must fail once ctx ends: Build waits for it.
func (b *Builder) Build(ctx context.Context, req Request, src io.Reader, log io.Writer) (digest string, err error) {
	if err := req.check(); err != nil {
		return "", fmt.Errorf("imagebuild: %w", err)
	}
	select {
	case b.building <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-b.building }()

	// A daemon that died as it built left its container.
	if err := b.removeContainer(ctx); err != nil {
		return "", err
	}
	defer func() {
		if err := b.removeContainer(context.WithoutCancel(ctx)); err != nil {
			b.log.Warn("imagebuild: a build's container stays until the next build", "err", err)
		}
	}()
	// Podman keeps no log of the container's: its output goes to log alone.
	if err := b.runLogged(ctx, "create the builder", podmancmd.Command{Stderr: log, Args: []string{
		"create", "--name", containerName, "--userns=auto:size=65536", "--log-driver=none", BuilderImage,
		"buildah", "build", "--platform=" + req.Platform, "--storage-driver=vfs", "--isolation=chroot", "--disable-compression=false", "--tag", "oci:" + outDir, srcDir,
	}}); err != nil {
		return "", err
	}
	if err := b.run(ctx, "copy the folder in", podmancmd.Command{Stdin: src, Args: []string{"cp", "-", containerName + ":" + srcDir}}); err != nil {
		return "", err
	}
	if err := b.runLogged(ctx, "the build failed", podmancmd.Command{Stdout: log, Stderr: log, Args: []string{"start", "--attach", containerName}}); err != nil {
		return "", b.explain(ctx, req, err)
	}
	return b.copyOut(ctx, req)
}

// cannotRun matches the two lines that Buildah's chroot isolation writes of a
// step whose program the kernel can't run (chroot/run_common.go in its
// source): one for another CPU type, without an emulator. Before the first
// step for another type Buildah registers its image's QEMU with the kernel,
// for the build's container alone. If that fails it goes on, with a warning or
// without one, by the kernel's error.
var cannotRun = regexp.MustCompile(`(?m)^process failed to start with error: fork/exec .*: exec format error\nprocess exited with error: exec: not started$`)

// explain returns err, a build's failure, saying what is missing if a step
// for another CPU type couldn't run because the kernel is too old: from Linux
// 6.7 a container without root can register an emulator. An older kernel may
// have one that the machine's owner registered, so no build is refused
// beforehand.
func (b *Builder) explain(ctx context.Context, req Request, err error) error {
	failed, ok := errors.AsType[*FailedError](err)
	if !ok || !failed.cannotRun || req.Platform == "linux/"+runtime.GOARCH {
		return err
	}
	// Podman's word for it: on a Mac the containers' kernel is not this
	// system's.
	const what = "read the kernel's version"
	out, infoErr := podmancmd.Output(ctx, b.podman, what, podmancmd.Command{Args: []string{"info", "--format", "{{.Host.Kernel}}"}})
	if infoErr != nil {
		return errors.Join(err, fmt.Errorf("imagebuild: %w", infoErr))
	}
	var major, minor int
	if _, scanErr := fmt.Sscanf(podmancmd.FinalLine(out), "%d.%d", &major, &minor); scanErr != nil {
		return errors.Join(err, fmt.Errorf("imagebuild: %s: %q: %w", what, out, scanErr))
	}
	if major > 6 || major == 6 && minor >= 7 {
		return err
	}
	return &FailedError{Line: "needs emulation: Linux 6.7 or later", err: err}
}

// removeContainer removes the build's container, if there is one, with the
// volumes that podman made for it, where Buildah keeps its layers.
// It takes removeTimeout at most: what is left then, the next build removes.
func (b *Builder) removeContainer(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, removeTimeout)
	defer cancel()
	return b.run(ctx, "remove the builder", podmancmd.Command{Args: []string{"rm", "--force", "--time=0", "--volumes", "--ignore", containerName}})
}

// copyOut puts the image that the build wrote in the registry, as podman
// copies it out of the container, and returns its digest.
func (b *Builder) copyOut(ctx context.Context, req Request) (digest string, err error) {
	r, w := io.Pipe()
	pushed := make(chan struct{})
	go func() {
		defer close(pushed)
		digest, err = b.push(ctx, req, r)
		r.CloseWithError(err) // a push that failed ends the copy
	}()
	// A copy that failed fails the push, which reads the archive to its end.
	w.CloseWithError(b.run(ctx, "copy the image out", podmancmd.Command{Stdout: w, Args: []string{"cp", containerName + ":" + outDir, "-"}}))
	<-pushed
	return digest, err
}

// run runs podman; what names the run in its error.
func (b *Builder) run(ctx context.Context, what string, c podmancmd.Command) error {
	if _, err := podmancmd.Output(ctx, b.podman, what, c); err != nil {
		return fmt.Errorf("imagebuild: %w", err)
	}
	return nil
}

// runLogged runs podman as run does, with its output, or its Stderr alone,
// going to a log. An error once it wrote a line is a FailedError.
func (b *Builder) runLogged(ctx context.Context, what string, c podmancmd.Command) error {
	out := &tail{w: c.Stderr}
	if c.Stdout != nil {
		c.Stdout = out // the same log: one writer keeps the order
	}
	c.Stderr = out
	err := b.run(ctx, what, c)
	if line := podmancmd.FinalLine(out.end); err != nil && line != "" {
		return &FailedError{Line: line, cannotRun: out.cannotRun, err: err}
	}
	return err
}

// FailedError is the error of a build, or of the pull of its builder, that
// failed once it had written to the log: Line says why, and is the last it
// wrote, unless explain knows better.
type FailedError struct {
	Line      string
	cannotRun bool // what it wrote matches cannotRun
	err       error
}

func (e *FailedError) Error() string { return e.err.Error() + ": " + e.Line }

func (e *FailedError) Unwrap() error { return e.err }

// maxLine is the most bytes of a line that a failed build's error holds.
const maxLine = 1 << 10

// tail passes what it is written on to w, keeps the last maxLine bytes, and
// notes whether any of it matches cannotRun, in one Write or over several.
type tail struct {
	w         io.Writer
	end       []byte
	cannotRun bool
}

func (t *tail) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	t.end = append(t.end, p[:n]...)
	t.cannotRun = t.cannotRun || cannotRun.Match(t.end)
	t.end = t.end[max(0, len(t.end)-maxLine):]
	return n, err
}
