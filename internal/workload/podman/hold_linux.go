package podman

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/szatmary/homestead/internal/devices"
)

// ensureHold has the placeholder container, devices.Hold, hold h, the device
// group's ID in the account's namespace, so that Podman gives it to no
// container without a device: while a container that maps an ID exists, even
// one never started, Podman's own ranges skip it. A placeholder that holds h
// already, by its label, is kept; any other, as one for an old h, is
// replaced. Its image, devices.HoldImage, is imported from an empty archive
// if it is missing, so nothing is pulled. Its error is Podman's last line.
func (e *engine) ensureHold(ctx context.Context, h uint32) error {
	label := strconv.FormatUint(uint64(h), 10)
	out, err := e.run(ctx, nil, e.podmanPath, "container", "inspect", "--format", `{{index .Config.Labels "`+devices.HoldLabel+`"}}`, devices.Hold)
	if err == nil && finalLine(out) == label {
		return nil
	}
	if err := e.podman(ctx, "rm", "--force", "--ignore", devices.Hold); err != nil {
		return err
	}
	if _, err := e.run(ctx, nil, e.podmanPath, "image", "exists", devices.HoldImage); err != nil {
		if err := e.importHoldImage(ctx); err != nil {
			return err
		}
	}
	return e.podman(ctx, "create", "--name", devices.Hold, "--label", devices.HoldLabel+"="+label,
		"--userns="+holdUserNS(h), devices.HoldImage, "/hold")
}

// holdUserNS is the user namespace of the placeholder: Podman's own range,
// with h at devices.G. It has no size, as the placeholder runs no process.
func holdUserNS(h uint32) string {
	return fmt.Sprintf("auto:gidmapping=%d:%d:1", devices.G, h)
}

// importHoldImage makes the placeholder's image, devices.HoldImage, from an
// empty archive, two tar blocks of zeros, in the data directory, which it
// removes after.
func (e *engine) importHoldImage(ctx context.Context) error {
	f, err := os.CreateTemp(e.dataDir, "hold-*.tar")
	if err != nil {
		return err
	}
	_, err = f.Write(make([]byte, 1024))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = e.podman(ctx, "import", f.Name(), devices.HoldImage)
	}
	if rerr := os.Remove(f.Name()); err == nil {
		err = rerr
	}
	return err
}

// podman runs podman with args; its error is the last line Podman wrote,
// which says why it failed, or, with none, the run's error.
func (e *engine) podman(ctx context.Context, args ...string) error {
	out, err := e.run(ctx, nil, e.podmanPath, args...)
	if err != nil {
		return errors.New(lastLine(out, err))
	}
	return nil
}
