package rootfix

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/service"
)

// A release that the node's daemon has staged (release.StageDir), which
// homestead-fix installs as root. The daemon's account owns the stage folder,
// so whoever has taken the daemon over chooses what is in it, and may change
// it at any moment. So nothing there is trusted, nor read twice:
//   - the manifest and its signature are read once, into memory, and nothing
//     more is done unless a key built into this program signed the manifest;
//   - the archive is copied to a folder only root can enter, its checksum
//     taken as it is copied, and from then on only the copy is read;
//   - each is opened in the stage folder, not by its path, without following
//     a link or waiting on a pipe, must be a file, and is read up to a limit.
//
// No error tells what a staged file holds: one may be a hard link to a file
// that only root can read.

// copiesName is the folder in root's own that holds the archive's copy and
// the programs unpacked from it, and updateLock the file there that a run
// locks.
const (
	copiesName = "update"
	updateLock = "update.lock"
)

// Update is what InstallStaged works with.
type Update struct {
	// DataDir is the data directory of the node's daemon.
	DataDir string
	// Folder is root's own, which holds the copies.
	Folder Folder
	// System is this machine's, as OS-ARCH, and Version this program's
	// release, which is installed.
	System, Version string
	// Verify is release.Verify, and ProgramVersion release.ProgramVersion.
	// Tests, whose releases are signed with keys of their own and hold no real
	// programs, pass their own.
	Verify         func(manifest, sig []byte) (release.Manifest, error)
	ProgramVersion func(path string) (string, error)
	// Host is the machine, whose Out is told what was done.
	Host service.Host
}

// InstallStaged installs the release that the node's daemon staged: it puts
// the programs in place, and runs the new homestead install, which on Linux
// ends this program as it restarts the daemon (service.InstallAgain). staged
// is false if the stage folder holds no manifest, and then it does nothing.
// It refuses a release that no built-in key signed, and one older than what is
// installed. The release installed already is installed again: after an install
// that failed partway, the daemon that runs may still be the old one. One run
// goes at a time.
//
// Before homestead install runs, the manifest is removed from the stage
// folder: the daemon that the install starts finds nothing staged, or it would
// have the release installed over and over. So the daemon stages a release
// again to try it again.
func InstallStaged(ctx context.Context, u Update) (staged bool, err error) {
	stage, err := openStage(u.DataDir)
	if stage == nil || err != nil {
		return err != nil, err
	}
	defer func() { err = errors.Join(err, stage.Close()) }()
	unlock, err := u.Folder.lock(updateLock, false)
	switch {
	case errors.Is(err, errLocked):
		return true, errors.New("another update runs")
	case err != nil:
		return true, err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	m, err := u.verify(stage)
	if err != nil {
		return true, err
	}
	if err := u.Host.CheckUpdatable(ctx); err != nil {
		return true, err
	}
	if err := u.checkNotOlder(m); err != nil {
		return true, err
	}
	if err := u.put(ctx, stage, m); err != nil {
		return true, err
	}
	// The name is taken out of the folder that is open, whoever owns it. What
	// is there by now is not what was read, and doesn't matter.
	if err := unix.Unlinkat(int(stage.Fd()), release.ManifestName, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return true, fmt.Errorf("remove %s: %w", release.ManifestName, err)
	}
	fmt.Fprintf(u.Host.Out, "Put Homestead %s in %s.\n", m.Version, service.BinDir)
	return true, u.Host.InstallAgain(ctx)
}

// openStage opens the stage folder of the daemon whose data directory is
// dataDir: nil if it isn't there, or holds no manifest. The data directory's
// own path is root's to change, and may lead through a link of root's.
func openStage(dataDir string) (*os.File, error) {
	data, err := unix.Open(dataDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT):
		return nil, nil
	case err != nil:
		return nil, &os.PathError{Op: "open", Path: dataDir, Err: err}
	}
	defer unix.Close(data) // open for reading: nothing is lost
	name := filepath.Base(release.StageDir(dataDir))
	fd, err := unix.Openat(data, name, openUntrusted|unix.O_DIRECTORY, 0)
	switch {
	case errors.Is(err, unix.ENOENT):
		return nil, nil
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
		return nil, fmt.Errorf("%s is not a folder", name)
	case err != nil:
		return nil, fmt.Errorf("open %s: %w", name, err)
	}
	stage := os.NewFile(uintptr(fd), name)
	var st unix.Stat_t
	switch err := unix.Fstatat(fd, release.ManifestName, &st, unix.AT_SYMLINK_NOFOLLOW); {
	case errors.Is(err, unix.ENOENT):
		return nil, stage.Close()
	case err != nil:
		return nil, errors.Join(fmt.Errorf("look for %s: %w", release.ManifestName, err), stage.Close())
	}
	return stage, nil
}

// copyStaged copies the file name of the stage folder to w, if it is a file
// of at most limit bytes.
func copyStaged(w io.Writer, stage *os.File, name string, limit int64) (err error) {
	fd, err := unix.Openat(int(stage.Fd()), name, openUntrusted, 0)
	switch {
	case errors.Is(err, unix.ENOENT):
		return fmt.Errorf("%s is missing", name)
	case errors.Is(err, unix.ELOOP):
		return fmt.Errorf("%s is not a file", name)
	case err != nil:
		return fmt.Errorf("open %s: %w", name, err)
	}
	f := os.NewFile(uintptr(fd), name)
	defer func() { err = errors.Join(err, f.Close()) }()
	switch info, err := f.Stat(); {
	case err != nil:
		return err
	case !info.Mode().IsRegular():
		return fmt.Errorf("%s is not a file", name)
	case info.Size() > limit:
		return fmt.Errorf("%s is too large", name)
	}
	// It may grow as it is read.
	switch n, err := io.Copy(w, io.LimitReader(f, limit+1)); {
	case err != nil:
		return fmt.Errorf("copy %s: %w", name, err)
	case n > limit:
		return fmt.Errorf("%s is too large", name)
	}
	return nil
}

// verify returns the staged release's manifest, once its signature holds.
func (u Update) verify(stage *os.File) (release.Manifest, error) {
	var manifest, sig bytes.Buffer
	if err := copyStaged(&manifest, stage, release.ManifestName, release.MaxManifest); err != nil {
		return release.Manifest{}, err
	}
	if err := copyStaged(&sig, stage, release.SignatureName, release.MaxManifest); err != nil {
		return release.Manifest{}, err
	}
	return u.Verify(manifest.Bytes(), sig.Bytes())
}

// checkNotOlder refuses the release of m if it is older than this program,
// which homestead install put in place, or than a program in service.BinDir: an
// install that was cut short leaves some of each release. A program that isn't
// there is of no release.
func (u Update) checkNotOlder(m release.Manifest) error {
	installed := []string{u.Version}
	for _, p := range release.Programs(u.System) {
		switch v, err := u.ProgramVersion(filepath.Join(u.Host.Root, service.BinDir, p)); {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return err
		default:
			installed = append(installed, v)
		}
	}
	for _, v := range installed {
		switch order, err := release.Compare(m.Version, v); {
		case err != nil:
			return err
		case order < 0:
			return fmt.Errorf("%s is older than %s, which is installed", m.Version, v)
		}
	}
	return nil
}

// put puts the programs of the staged release, whose manifest is m, in
// place, from copies that only root can reach, which it then removes. It
// first removes those that a run cut short left.
func (u Update) put(ctx context.Context, stage *os.File, m release.Manifest) (err error) {
	copies := filepath.Join(u.Folder.Dir, copiesName)
	if err := os.RemoveAll(copies); err != nil {
		return err
	}
	if err := os.Mkdir(copies, 0o700); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(copies)) }()
	archive, err := u.copyArchive(copies, stage, m)
	if err != nil {
		return err
	}
	if err := u.unpack(copies, archive, m.Version); err != nil {
		return err
	}
	return u.Host.PutPrograms(ctx, copies, release.Programs(u.System))
}

// copyArchive copies the staged archive for this system to the folder copies,
// and returns the copy's path, once its checksum, taken as it is copied, is the
// one in m.
func (u Update) copyArchive(copies string, stage *os.File, m release.Manifest) (path string, err error) {
	name := release.ArchiveName(u.System)
	want, err := m.Sum(name)
	if err != nil {
		return "", err
	}
	path = filepath.Join(copies, name)
	archive, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, archive.Close()) }()
	sum := sha256.New()
	if err := copyStaged(io.MultiWriter(archive, sum), stage, name, release.MaxArchive); err != nil {
		return "", err
	}
	if hex.EncodeToString(sum.Sum(nil)) != want {
		return "", fmt.Errorf("%s is damaged", name)
	}
	return path, nil
}

// unpack unpacks the programs of the archive at path, the copy, into the
// folder copies. Each must be of version.
func (u Update) unpack(copies, path, version string) (err error) {
	archive, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, archive.Close()) }()
	if err := release.Extract(archive, u.System, copies); err != nil {
		return err
	}
	for _, p := range release.Programs(u.System) {
		switch v, err := u.ProgramVersion(filepath.Join(copies, p)); {
		case err != nil:
			return err
		case v != version:
			return fmt.Errorf("the archive's %s is %s, not %s", p, v, version)
		}
	}
	return nil
}
