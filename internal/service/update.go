package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// BinDir is the folder that a release's programs go in: where install.sh puts
// them, and where homestead-fix does as it updates them.
const BinDir = "/usr/local/bin"

// installedBinary is the homestead that the service of a machine that updates
// itself runs.
const installedBinary = BinDir + "/homestead"

// CheckUpdatable refuses a machine whose programs PutPrograms and
// InstallAgain can't update: one with no service, one whose service runs a
// homestead elsewhere than in BinDir, as install.sh refuses it, and one where
// an account other than root's could change BinDir, or a folder above it, and
// so swap a program before root runs it.
func (h Host) CheckUpdatable(ctx context.Context) error {
	switch _, err := os.Stat(h.path(unitPath)); {
	case errors.Is(err, fs.ErrNotExist):
		return errors.New("homestead is not installed as a service")
	case err != nil:
		return fmt.Errorf("service: check for an installed service: %w", err)
	}
	runs, err := h.serviceBinary(ctx)
	if err != nil {
		return err
	}
	if runs != installedBinary {
		return fmt.Errorf("the service runs %s, not %s", runs, installedBinary)
	}
	return h.checkRootsOnly("Homestead's programs", installedBinary, os.Geteuid())
}

// PutPrograms puts programs, files in the folder from, which only root may
// change, in BinDir, as install.sh's put_programs does: owned by root, mode
// 0755, every one written beside its place first. Each then replaces the old
// one by a rename, which leaves a running daemon's file as it is. The caller
// must have run CheckUpdatable, and be root. One that fails, as on a full
// disk, leaves none of what it wrote beside.
func (h Host) PutPrograms(ctx context.Context, from string, programs []string) (err error) {
	next := func(program string) string { return filepath.Join(BinDir, program+".new") }
	defer func() {
		if err == nil {
			return
		}
		for _, p := range programs {
			if gone := os.Remove(h.path(next(p))); !errors.Is(gone, fs.ErrNotExist) {
				err = errors.Join(err, gone)
			}
		}
	}()
	for _, p := range programs {
		if err := h.run(ctx, "install", "-o", "root", "-g", rootGroup, "-m", "0755", filepath.Join(from, p), next(p)); err != nil {
			return err
		}
	}
	for _, p := range programs {
		if err := os.Rename(h.path(next(p)), h.path(filepath.Join(BinDir, p))); err != nil {
			return fmt.Errorf("service: put %s in place: %w", p, err)
		}
	}
	return nil
}

// InstallAgain runs the homestead install of the homestead in BinDir, which
// sets up the service for that release, and restarts it (runInstall). The
// caller may be a program that the daemon runs: on Linux the restart ends it,
// and the install goes on.
func (h Host) InstallAgain(ctx context.Context) error {
	if out, err := h.runInstall(ctx); err != nil {
		return fmt.Errorf("homestead install failed: %w: %s", err, bytes.TrimSpace(out))
	}
	return nil
}
