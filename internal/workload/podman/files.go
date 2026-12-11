// Package podman is the workload engine of Podman with systemd (spec §6.4):
// a container is a quadlet file in the homestead account's own quadlet
// directory, which Podman's generator makes a unit of in the account's
// systemd manager, driven over D-Bus.
//
// This file is the part that compiles on every OS: the files, and the
// parsing of what the Doctor reads.
package podman

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/workload"
)

// Header is the first line of every file Homestead writes. It is how
// Homestead knows its own files from anyone else's.
//
// Never change it, by so much as a byte: every node's files carry it, and
// once it changed, each of them would be a file Homestead did not write. It
// would never be removed or rewritten again, and its container would fail.
const Header = "# Written by Homestead; changes made here are overwritten."

const (
	filePrefix = "homestead-"
	fileSuffix = ".container"

	// startTimeout is the unit's TimeoutStartSec unless the file sets one:
	// systemd's default of 90 seconds includes the image pull, which a large
	// image over a slow link can exceed forever.
	startTimeout = "900"
)

func fileName(name string) string { return filePrefix + name + fileSuffix }

// foreignFileError is a file that Homestead did not write, in the way of the
// operation; it is a workload.ErrForeignFile.
type foreignFileError struct{ file string }

func (e *foreignFileError) Error() string {
	return "a file Homestead did not write is called " + e.file
}

func (e *foreignFileError) Is(target error) bool { return target == workload.ErrForeignFile }

// startsWithHeader reports whether the file at path, a regular file, starts
// with the Header line. It reads no more than that line can take: the Header
// and a CRLF.
func startsWithHeader(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	start := make([]byte, len(Header)+len("\r\n"))
	n, err := io.ReadFull(f, start)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return false, err
	}
	line, _, _ := bytes.Cut(start[:n], []byte("\n"))
	return string(bytes.TrimSuffix(line, []byte("\r"))) == Header, nil
}

// logDir is where the account's container logs are, in dataDir.
func logDir(dataDir string) string { return filepath.Join(dataDir, "logs") }

// runLogPath is the file that systemd appends what Podman wrote in a run of
// the container to, and containerLogPath the k8s-file log of what the
// container wrote, both in logDir.
func runLogPath(logDir, name string) string       { return filepath.Join(logDir, name+".podman.log") }
func containerLogPath(logDir, name string) string { return filepath.Join(logDir, name+".log") }

// render is the content of a container's file: the Header, then q, the
// stored quadlet, without the lines that decide when it starts
// (quadlet.WithoutIgnored), and with the keys that only the engine sets: its
// own user namespace, and logs that the account can read, in dataDir. It has
// TimeoutStartSec=900 in its [Service] section unless q sets one there
// (quadlet.WithDefault). q must pass quadlet.Allow. The Header ends with q's
// own line ending, as the lines added do: CRLF if q's first line ends so.
func render(q []byte, name, dataDir string) []byte {
	eol := "\n"
	if i := bytes.IndexByte(q, '\n'); i > 0 && q[i-1] == '\r' {
		eol = "\r\n"
	}
	dir := logDir(dataDir)
	file := quadlet.WithoutIgnored(q)
	file = quadlet.WithKey(file, "Container", "UserNS", "auto")
	file = quadlet.WithKey(file, "Container", "LogDriver", "k8s-file")
	file = quadlet.WithKey(file, "Container", "PodmanArgs", "--log-opt=path="+containerLogPath(dir, name))
	file = quadlet.WithKey(file, "Service", "StandardOutput", "append:"+runLogPath(dir, name))
	file = quadlet.WithKey(file, "Service", "StandardError", "append:"+runLogPath(dir, name))
	return append([]byte(Header+eol), quadlet.WithDefault(file, "Service", "TimeoutStartSec", startTimeout)...)
}

// installed returns the names of the containers whose files in dir Homestead
// wrote, sorted. A dir that does not exist yet holds none.
func installed(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", dir, err)
	}
	var names []string
	for _, e := range entries {
		f := e.Name()
		if !e.Type().IsRegular() || !strings.HasPrefix(f, filePrefix) || !strings.HasSuffix(f, fileSuffix) {
			continue
		}
		own, err := startsWithHeader(filepath.Join(dir, f))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", f, err)
		}
		if own {
			names = append(names, strings.TrimSuffix(strings.TrimPrefix(f, filePrefix), fileSuffix))
		}
	}
	sort.Strings(names)
	return names, nil
}

// ownFile reports whether anything is at path, and whether it is a file
// Homestead wrote. Anything else there is a foreignFileError: a file that
// does not start with the Header, and anything that is not a regular file,
// such as a symlink, which is never followed, or a FIFO, which is never
// opened.
func ownFile(path string) (exists bool, err error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	if !fi.Mode().IsRegular() {
		return true, &foreignFileError{file: filepath.Base(path)}
	}
	own, err := startsWithHeader(path)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	if !own {
		return true, &foreignFileError{file: filepath.Base(path)}
	}
	return true, nil
}

// writeFile writes homestead-<name>.container in dir, creating dir if it is
// missing, 0700, atomically and readable by its owner alone: environment values
// may be private. changed is false if the file held content already. A file
// that Homestead did not write is not touched.
func writeFile(dir, name string, content []byte) (changed bool, err error) {
	path := filepath.Join(dir, fileName(name))
	exists, err := ownFile(path)
	if err != nil {
		return false, err
	}
	if exists {
		have, err := os.ReadFile(path)
		if err != nil {
			return false, fmt.Errorf("read %s: %w", fileName(name), err)
		}
		if string(have) == string(content) {
			return false, nil
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, fmt.Errorf("create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".homestead-*.tmp") // mode 0600
	if err != nil {
		return false, fmt.Errorf("write %s: %w", fileName(name), err)
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	_, werr := tmp.Write(content)
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return false, fmt.Errorf("write %s: %w", fileName(name), werr)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return false, fmt.Errorf("write %s: %w", fileName(name), err)
	}
	return true, nil
}

// removeFile deletes homestead-<name>.container from dir if Homestead wrote
// it. A file already gone is done; one Homestead did not write is not
// touched.
func removeFile(dir, name string) error {
	path := filepath.Join(dir, fileName(name))
	exists, err := ownFile(path)
	if err != nil || !exists {
		return err
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove %s: %w", fileName(name), err)
	}
	return nil
}

// minMajor and minMinor are the first Podman with quadlets.
const (
	minMajor = 4
	minMinor = 4
)

// parsePodmanVersion reads the output of `podman --version`:
// "podman version 4.9.3".
func parsePodmanVersion(out string) (major, minor, patch int, err error) {
	f := strings.Fields(out)
	if len(f) < 3 || f[0] != "podman" || f[1] != "version" {
		return 0, 0, 0, fmt.Errorf("podman --version said %q, not \"podman version X.Y.Z\"", strings.TrimSpace(out))
	}
	if _, err := fmt.Sscanf(f[2], "%d.%d.%d", &major, &minor, &patch); err != nil {
		return 0, 0, 0, fmt.Errorf("podman --version said %q, not \"podman version X.Y.Z\"", strings.TrimSpace(out))
	}
	return major, minor, patch, nil
}

// podmanCheck is the Doctor's Podman check, from the output and the error of
// running `podman --version` and the content of /etc/os-release.
func podmanCheck(out string, runErr error, osRelease []byte) doctor.Check {
	c := doctor.Check{Name: "Podman"}
	if runErr != nil {
		if errors.Is(runErr, exec.ErrNotFound) {
			c.Found = "not installed"
			c.Fix = installFix(osRelease)
			return c
		}
		c.Found = "podman --version failed: " + runErr.Error()
		c.Fix = "run podman --version on this node to see why it fails"
		return c
	}
	major, minor, patch, err := parsePodmanVersion(out)
	if err != nil {
		c.Found = err.Error()
		c.Fix = "install Podman 4.4 or later"
		return c
	}
	c.Found = fmt.Sprintf("%d.%d.%d", major, minor, patch)
	if major < minMajor || (major == minMajor && minor < minMinor) {
		c.Fix = "quadlets need Podman 4.4 or later; this node has " + c.Found
		return c
	}
	c.OK = true
	return c
}

// installFix is the fix for a node without Podman, by the family of its OS,
// read from the ID and ID_LIKE of its /etc/os-release: the one-line fix.
func installFix(osRelease []byte) string {
	var ids []string
	for _, line := range strings.Split(string(osRelease), "\n") {
		key, val, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && (key == "ID" || key == "ID_LIKE") {
			ids = append(ids, strings.Fields(strings.Trim(val, `"'`))...)
		}
	}
	for _, id := range ids {
		switch id {
		case "debian", "ubuntu", "raspbian":
			return "sudo apt install podman"
		}
	}
	for _, id := range ids {
		if id == "fedora" {
			return "sudo dnf install podman"
		}
	}
	return "install Podman 4.4 or later"
}
