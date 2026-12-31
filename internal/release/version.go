package release

import (
	"debug/buildinfo"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
)

// VersionFrom returns info's main module version, as the heartbeats report
// it: a pseudo-version naming the commit, with +dirty when the tree had
// uncommitted changes; a tag; or (devel). It is an error when ok is false
// (the binary has no build information) or the version is empty. A program's
// own is VersionFrom(debug.ReadBuildInfo()).
func VersionFrom(info *debug.BuildInfo, ok bool) (string, error) {
	if !ok {
		return "", errors.New("this binary has no build information, so its version is unknown: build it with go build")
	}
	if info.Main.Version == "" {
		return "", errors.New("the build information of this binary has no main module version")
	}
	return info.Main.Version, nil
}

// ErrDamaged is ProgramVersion's error for a file that was opened and read, and
// whose content is no program, or one with no version.
var ErrDamaged = errors.New("not a program with a version")

// ProgramVersion returns the version of the Homestead program in the file at
// path, whatever system it was built for. A file whose content is at fault is
// ErrDamaged. One that can't be opened or read is not: nothing is known of it.
func ProgramVersion(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close() // open for reading: nothing is lost
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	version, err := versionIn(f, info.Size())
	if err != nil {
		return "", fmt.Errorf("the version of %s: %w", filepath.Base(path), err)
	}
	return version, nil
}

// versionIn returns the version of the program in the first size bytes of r.
// buildinfo takes a read that fails for a file that is no program, so the
// failure is noted as it happens (readErrors).
func versionIn(r io.ReaderAt, size int64) (string, error) {
	noted := &readErrors{r: r}
	// The section keeps the offsets that a damaged file names within the file.
	info, err := buildinfo.Read(io.NewSectionReader(noted, 0, size))
	if noted.err != nil {
		return "", noted.err
	}
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrDamaged, err)
	}
	version, err := VersionFrom(info, true)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrDamaged, err)
	}
	return version, nil
}

// readErrors reads r, and keeps the first error of a read, but for its end.
type readErrors struct {
	r   io.ReaderAt
	err error
}

func (r *readErrors) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.r.ReadAt(p, off)
	if err != nil && err != io.EOF && r.err == nil {
		r.err = err
	}
	return n, err
}
