// Package podman is the workload engine of Podman with systemd (spec §6.4):
// a container is a quadlet file in /etc/containers/systemd, which Podman's
// generator makes a systemd unit of, and systemd is driven over D-Bus.
//
// This file is the part that compiles on every OS: the files, and the
// parsing of what the Doctor reads.
package podman

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/workload"
)

// Dir is where Podman's quadlet generator looks for system containers.
const Dir = "/etc/containers/systemd"

// Header is the first line of every file Homestead writes. It is how
// Homestead knows its own files from anyone else's.
const Header = "# Written by Homestead; changes made here are overwritten."

const (
	filePrefix = "homestead-"
	fileSuffix = ".container"

	// startTimeout is the unit's TimeoutStartSec unless the file sets one:
	// systemd's default of 90 seconds includes the image pull, which a large
	// image over a slow link can exceed forever.
	startTimeout = "TimeoutStartSec=900"
)

func fileName(name string) string { return filePrefix + name + fileSuffix }

// foreignFileError is a file that Homestead did not write, in the way of the
// operation; it is a workload.ErrForeignFile.
type foreignFileError struct{ file string }

func (e *foreignFileError) Error() string {
	return "a file Homestead did not write is called " + e.file
}

func (e *foreignFileError) Is(target error) bool { return target == workload.ErrForeignFile }

// firstLine returns the first line of the file at path, without its line
// ending.
func firstLine(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	line, err := bufio.NewReader(f).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// render is the content of a container's file: the Header, then the stored
// quadlet, with TimeoutStartSec=900 in its [Service] section unless the file
// sets one (the section is added at the end if the file has none). The
// file's own line ending, LF or CRLF, is kept in the lines added.
func render(quadlet []byte) []byte {
	eol := "\n"
	if strings.Contains(string(quadlet), "\r\n") {
		eol = "\r\n"
	}
	lines := strings.SplitAfter(string(quadlet), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	section := ""
	service := -1 // index of the first [Service] header line
	hasTimeout := false
	for i, line := range lines {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]"):
			section = t
			if section == "[Service]" && service < 0 {
				service = i
			}
		case section == "[Service]" && strings.HasPrefix(t, "TimeoutStartSec="):
			hasTimeout = true
		}
	}

	var b strings.Builder
	b.WriteString(Header + eol)
	switch {
	case hasTimeout:
		b.WriteString(strings.Join(lines, ""))
	case service >= 0:
		b.WriteString(strings.Join(lines[:service+1], ""))
		if !strings.HasSuffix(lines[service], "\n") {
			b.WriteString(eol)
		}
		b.WriteString(startTimeout + eol)
		b.WriteString(strings.Join(lines[service+1:], ""))
	default:
		b.WriteString(strings.Join(lines, ""))
		if len(lines) > 0 && !strings.HasSuffix(lines[len(lines)-1], "\n") {
			b.WriteString(eol)
		}
		b.WriteString(eol + "[Service]" + eol + startTimeout + eol)
	}
	return []byte(b.String())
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
		first, err := firstLine(filepath.Join(dir, f))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", f, err)
		}
		if first == Header {
			names = append(names, strings.TrimSuffix(strings.TrimPrefix(f, filePrefix), fileSuffix))
		}
	}
	sort.Strings(names)
	return names, nil
}

// ownFile reports whether the file at path exists and Homestead wrote it. A
// file that exists and is not Homestead's is a foreignFileError.
func ownFile(path string) (exists bool, err error) {
	first, err := firstLine(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	if first != Header {
		return true, &foreignFileError{file: filepath.Base(path)}
	}
	return true, nil
}

// writeFile writes homestead-<name>.container in dir, creating dir if it is
// missing, atomically and readable by its owner alone: environment values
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
	if err := os.MkdirAll(dir, 0o755); err != nil {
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

// installFix is the one-line fix for a node without Podman, by the family of
// its OS, read from the ID and ID_LIKE of its /etc/os-release.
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
