package release

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
)

// licenses are the files of an archive that are no programs.
var licenses = []string{"LICENSE", "THIRD_PARTY_LICENSES"}

// Extract writes the programs of archive, a release's archive for system, to
// new files in the folder dir, by their names, for the caller alone. It takes
// an archive that holds each of the system's programs once, and the licenses,
// each a plain file at the archive's top, and nothing else.
func Extract(archive io.Reader, system, dir string) error {
	unzipped, err := gzip.NewReader(archive)
	if err != nil {
		return fmt.Errorf("read the archive: %w", err)
	}
	files := tar.NewReader(unzipped)
	missing := Programs(system)
	for {
		entry, err := files.Next()
		switch {
		case err == io.EOF && len(missing) > 0:
			return fmt.Errorf("the archive has no %s", missing[0])
		case err == io.EOF:
			return nil
		case err != nil:
			return fmt.Errorf("read the archive: %w", err)
		case entry.Typeflag != tar.TypeReg:
			return fmt.Errorf("the archive's %q is not a file", entry.Name)
		}
		if slices.Contains(licenses, entry.Name) {
			continue
		}
		at := slices.Index(missing, entry.Name)
		if at < 0 {
			return fmt.Errorf("the archive holds %q, which is not a program of %s, or is there twice", entry.Name, system)
		}
		missing = slices.Delete(missing, at, at+1)
		if entry.Size > maxProgram {
			return fmt.Errorf("the archive's %s is too large", entry.Name)
		}
		if err := writeProgram(filepath.Join(dir, entry.Name), files); err != nil {
			return fmt.Errorf("unpack %s: %w", entry.Name, err)
		}
	}
}

// writeProgram writes what r holds to a new file at path.
func writeProgram(path string, r io.Reader) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	_, err = io.Copy(f, r)
	return err
}
