package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/rootfolder"
)

// BinDir is the folder that a release's programs go in: where install.sh puts
// them, and homestead-fix as it updates them.
const BinDir = "/usr/local/bin"

// installedBinary is the homestead that the service of a machine that updates
// itself runs.
const installedBinary = BinDir + "/homestead"

// updatePrefix begins the name of the folder in BinDir that homestead-fix puts
// a release's programs in first (InstallUpdate). install.sh makes one of its
// own, also in BinDir: the programs are renamed from there, and the new
// homestead, which does that, can run there, as it might not in a folder for
// data. Each update makes a new one, so that an install which systemd starts
// late never finds a later update's programs half copied.
const updatePrefix = ".homestead-update."

// system is this machine's, as OS-ARCH.
const system = runtime.GOOS + "-" + runtime.GOARCH

// programsLock is the file in root's own folder that whoever replaces the
// programs in BinDir, or writes the fix helper or the service's unit from them,
// holds locked meanwhile (locked).
const programsLock = "programs.lock"

// lockWait is how long they wait for programsLock: longer than one holds it on
// a slow disk. A variable, which tests shorten.
var lockWait = 30 * time.Second

// errLocked is locked's error after lockWait.
var errLocked = errors.New("another install is replacing Homestead's programs: try again in a moment")

// locked runs do holding programsLock. do must wait for nothing that the
// daemon's account has a hand in: that would keep a person from installing.
func (h Host) locked(do func() error) (err error) {
	folder := rootfolder.Folder{Dir: h.path(rootfolder.Path), Owner: uint32(os.Geteuid())}
	unlock, err := folder.Lock(programsLock, lockWait)
	switch {
	case errors.Is(err, rootfolder.ErrLocked):
		return errLocked
	case err != nil:
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	return do()
}

// ownPrograms runs do holding programsLock, if the homestead at binary, and the
// fix helper at helper, are of this program's own release. If not, another
// install has put its programs there since this one started, and has written, or
// goes on to write, its own helper and unit.
func (h Host) ownPrograms(binary, helper string, do func() error) error {
	return h.locked(func() error {
		for _, path := range []string{binary, helper} {
			switch v, err := h.ProgramVersion(path); {
			case err != nil:
				return err
			case v != h.Version:
				return fmt.Errorf("%s is %s, not %s: another install replaced it, or only some of the programs were copied", path, v, h.Version)
			}
		}
		return do()
	})
}

// CheckUpdatable refuses a machine whose programs InstallUpdate can't update:
// one with no service, one whose service runs a homestead elsewhere than in
// BinDir, as install.sh refuses it, and one where an account other than root's
// could change BinDir, or a folder above it, and so swap a program before root
// runs it. root is root's user ID, or a test's. The daemon asks before it
// downloads a release, and homestead-fix, which trusts nothing the daemon says,
// again. A refusal is short, as pages show it, and says what to do.
//
// Homebrew on an Intel Mac makes BinDir a person's. Making it root's would
// break Homebrew, so such a Mac is updated with the installer, which a person
// runs.
func (h Host) CheckUpdatable(ctx context.Context, root int) error {
	switch _, err := os.Stat(h.path(unitPath)); {
	case errors.Is(err, fs.ErrNotExist):
		return errors.New("Homestead isn't installed as a service: use the installer")
	case err != nil:
		return fmt.Errorf("service: check for an installed service: %w", err)
	}
	runs, err := h.serviceBinary(ctx)
	if err != nil {
		return err
	}
	if runs != installedBinary {
		return fmt.Errorf("the service runs %s: use the installer", runs)
	}
	dir, err := h.othersFolder("Homestead's programs", installedBinary, root)
	switch {
	case dir == nil || err != nil:
		return err
	case dir.owner != root:
		return fmt.Errorf("%s isn't root's: use the installer", dir.path)
	}
	return fmt.Errorf("others can change %s: run sudo chmod go-w %s", dir.path, dir.path)
}

// newest returns the newest release of known, one that is installed for
// certain, and those of the programs in BinDir and the installed fix helper. An
// install that was cut short leaves some of each release. A program that isn't
// there has none.
//
// Nor has one that is damaged, as by a power cut: its file was read, and its
// content gives no version. It says so, and leaves it out, so that a release can
// replace it. known holds still, and the daemon's account can't change what a
// program holds. A program that can't be opened or read is an error: it may be
// a newer release, and the account can bring that about, as by filling the
// system's table of open files.
func (h Host) newest(known string) (string, error) {
	newest := known
	paths := []string{HelperPath}
	for _, p := range release.Programs(system) {
		paths = append(paths, filepath.Join(BinDir, p))
	}
	for _, path := range paths {
		v, err := h.ProgramVersion(h.path(path))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil && !errors.Is(err, release.ErrDamaged):
			return "", fmt.Errorf("can't tell which release is installed: %w", err)
		case err == nil:
			_, err = release.Compare(v, v) // an error if v is no release's
		}
		if err != nil {
			fmt.Fprintf(h.Out, "%s is damaged, so its version isn't compared: %v\n", path, err)
			continue
		}
		switch order, err := release.Compare(v, newest); {
		case err != nil:
			return "", err
		case order > 0:
			newest = v
		}
	}
	return newest, nil
}

// CheckNotOlder refuses the release version if it is older than what is
// installed (newest), and returns that.
func (h Host) CheckNotOlder(version, known string) (newest string, err error) {
	if newest, err = h.newest(known); err != nil {
		return "", err
	}
	switch order, err := release.Compare(version, newest); {
	case err != nil:
		return "", err
	case order < 0:
		return "", fmt.Errorf("%s is older than %s, which is installed", version, newest)
	}
	return newest, nil
}

// PutPrograms puts the programs of this release, which are in the folder from,
// in BinDir. from must be a folder in BinDir that only root may change, and is
// gone after. Each program replaces the old one by a rename, which leaves a
// running daemon's file as it is, and is on the disk before, so that a power
// cut leaves the old one or the new whole.
//
// With notOlderThan, a release that is installed for certain, it refuses to put
// an older release over a newer one. It compares under the lock that it
// renames under, so no install that takes the lock comes between. With "", as
// for a person, who may want an older release, it compares nothing.
func (h Host) PutPrograms(from, notOlderThan string) (err error) {
	bin := h.path(BinDir)
	in, err := filepath.EvalSymlinks(filepath.Dir(from))
	if err != nil {
		return fmt.Errorf("service: %w", err)
	}
	if real, err := filepath.EvalSymlinks(bin); err != nil || in != real {
		return errors.Join(fmt.Errorf("service: the programs to put in %s are in %s, not in a folder in it", BinDir, from), err)
	}
	programs := release.Programs(system)
	for _, p := range programs {
		path := filepath.Join(from, p)
		if err := checkBinary(p, path); err != nil {
			return err
		}
		switch v, err := h.ProgramVersion(path); {
		case err != nil:
			return err
		case v != h.Version:
			return fmt.Errorf("%s is %s, not %s", path, v, h.Version)
		}
		if err := syncPath(path); err != nil {
			return fmt.Errorf("service: %w", err)
		}
	}
	// Open before the renames, so that they are not made if it can't be.
	folder, err := os.Open(bin)
	if err != nil {
		return fmt.Errorf("service: %w", err)
	}
	defer func() { err = errors.Join(err, folder.Close()) }()
	if err := h.locked(func() error {
		if notOlderThan != "" {
			if _, err := h.CheckNotOlder(h.Version, notOlderThan); err != nil {
				return err
			}
		}
		for _, p := range programs {
			if err := os.Rename(filepath.Join(from, p), filepath.Join(bin, p)); err != nil {
				return fmt.Errorf("service: put %s in place: %w", p, err)
			}
		}
		return folder.Sync()
	}); err != nil {
		return err
	}
	return os.Remove(from)
}

// PutAndInstall is homestead install --put: it puts the programs beside binary,
// the homestead that this is, in BinDir (PutPrograms), and installs the service
// for them there (Install).
func PutAndInstall(ctx context.Context, h Host, binary, notOlderThan, dataDir string) error {
	if err := h.PutPrograms(filepath.Dir(binary), notOlderThan); err != nil {
		return err
	}
	installed, err := filepath.EvalSymlinks(h.path(installedBinary))
	if err != nil {
		return fmt.Errorf("service: %w", err)
	}
	return Install(ctx, h, installed, dataDir)
}

// InstallUpdate installs the release whose programs are in the folder from,
// which only root may change, as install.sh does: it copies them, as root's and
// mode 0755, to a new folder in BinDir that only root can enter, mode 0700, and
// has the new homestead there put them in place and install the service
// (PutAndInstall), unless it is older than notOlderThan, or than what is installed by then. ready is called just before,
// once the copies are made. The caller must have run CheckUpdatable, be root,
// and see to it that one InstallUpdate runs at a time. It may be a program that
// the daemon runs: on Linux the restart ends it, and the install goes on.
func (h Host) InstallUpdate(ctx context.Context, from, notOlderThan string, ready func() error) (err error) {
	if err := h.clearUpdates(ctx); err != nil {
		return err
	}
	made, err := os.MkdirTemp(h.path(BinDir), updatePrefix)
	if err != nil {
		return fmt.Errorf("service: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, h.clearUpdates(ctx))
		}
	}()
	dir := filepath.Join(BinDir, filepath.Base(made))
	for _, p := range release.Programs(system) {
		if err := h.run(ctx, "install", "-o", "root", "-g", rootGroup, "-m", "0755", filepath.Join(from, p), filepath.Join(dir, p)); err != nil {
			return err
		}
	}
	if err := ready(); err != nil {
		return err
	}
	out, err := h.runInstall(ctx, filepath.Join(dir, "homestead"), "install", "--put", "--not-older-than", notOlderThan)
	if err != nil {
		return fmt.Errorf("homestead install failed: %w: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

// clearUpdates removes the folders of updates that were cut short, or failed.
// It refuses while an install of an earlier one runs still, and uses its own.
func (h Host) clearUpdates(ctx context.Context) error {
	switch runs, err := h.installRuns(ctx); {
	case err != nil:
		return err
	case runs:
		return errors.New("another update runs")
	}
	entries, err := os.ReadDir(h.path(BinDir))
	if err != nil {
		return fmt.Errorf("service: %w", err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), updatePrefix) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(h.path(BinDir), entry.Name())); err != nil {
			return fmt.Errorf("service: %w", err)
		}
	}
	return nil
}
