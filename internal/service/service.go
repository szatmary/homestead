// Package service makes `homestead daemon` this machine's system service
// (spec §5, `homestead install` and `homestead uninstall`): a systemd unit
// on Linux, and a launchd daemon on macOS. The service runs the daemon as
// root, from boot, once the network is up, and starts it again whenever it
// stops.
//
// The files split it by system: this one holds what both share, and the
// text of the files each system's service needs, which every system's tests
// check; service_linux.go and service_darwin.go hold where each system keeps
// them, and how each installs and uninstalls the service.
package service

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/szatmary/homestead/internal/nodefiles"
)

// label is the launchd daemon's name.
const label = "org.homestead.daemon"

// fileMode is the mode of the files Install writes: root writes them, and
// every system may read them, as launchd and newsyslog require.
const fileMode = 0o644

// writtenBy heads each file Install writes, for whoever opens it.
const writtenBy = "Written by homestead install. homestead uninstall removes it."

// logPath is the daemon's log on macOS, where launchd writes its output
// (launchdPlist), and which newsyslog rotates (newsyslogEntry). On Linux,
// the journal keeps the daemon's output.
const logPath = "/Library/Logs/homestead.log"

// Install writes the service's unit, which runs the daemon at binaryPath
// with the data directory dataDir, and starts the service. It makes dataDir
// first, mode 0700 (nodefiles.PrepareDir). Both paths must be absolute, and
// the binary one that group and others can neither change nor replace
// (checkBinary). It must run as root, and is refused where the service is
// installed already: Uninstall it first.
func Install(binaryPath, dataDir string) error {
	if err := checkPath("the homestead binary", binaryPath); err != nil {
		return err
	}
	if err := checkPath("the data directory", dataDir); err != nil {
		return err
	}
	if err := checkBinary(binaryPath); err != nil {
		return err
	}
	if err := checkRoot("install"); err != nil {
		return err
	}
	switch _, err := os.Stat(unitPath); {
	case err == nil:
		return fmt.Errorf("service: the service is installed already, at %s: run homestead uninstall first", unitPath)
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("service: check for an installed service: %w", err)
	}
	if err := nodefiles.PrepareDir(dataDir); err != nil {
		return err
	}
	return install(unitFile(binaryPath, dataDir))
}

// Uninstall stops the service, and removes its unit. It leaves the data
// directory, and everything in it. It must run as root.
func Uninstall() error {
	if err := checkRoot("uninstall"); err != nil {
		return err
	}
	switch _, err := os.Stat(unitPath); {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("service: the service is not installed: %s does not exist", unitPath)
	case err != nil:
		return fmt.Errorf("service: check for an installed service: %w", err)
	}
	return uninstall()
}

// writeFile writes text, the service's file at path.
func writeFile(path, text string) error {
	if err := os.WriteFile(path, []byte(text), fileMode); err != nil {
		return fmt.Errorf("service: write %s: %w", path, err)
	}
	return nil
}

// removeFile removes the service's file at path.
func removeFile(path string) error {
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("service: remove %s: %w", path, err)
	}
	return nil
}

// checkPath refuses a path, of what, that is not absolute, or that holds a
// control character, which no unit can hold.
func checkPath(what, path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("service: the path of %s, %q, is not absolute", what, path)
	}
	if strings.ContainsFunc(path, unicode.IsControl) {
		return fmt.Errorf("service: the path of %s, %q, holds a control character", what, path)
	}
	return nil
}

// groupOrOtherWrite are the mode bits that let group or others write a file,
// or add, rename and remove a directory's entries.
const groupOrOtherWrite = 0o022

// checkBinary refuses the homestead binary at path, which the service runs
// as root, unless it is a file that only its owner may write, and no
// directory on its path lets group or others put another file in its place
// (writable by them, and not sticky: in a sticky directory, as /tmp, they
// cannot rename or remove what they do not own). Each refusal names the
// path, as key files others may read are refused.
func checkBinary(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("service: the homestead binary: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("service: the homestead binary, %s, is not a file", path)
	}
	if mode := info.Mode(); mode.Perm()&groupOrOtherWrite != 0 {
		return fmt.Errorf("service: the homestead binary %s, which the service runs as root, may be written by group or others (mode %04o): run chmod go-w on it", path, mode.Perm())
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err != nil {
			return fmt.Errorf("service: a directory on the homestead binary's path: %w", err)
		}
		if mode := info.Mode(); mode.Perm()&groupOrOtherWrite != 0 && mode&fs.ModeSticky == 0 {
			return fmt.Errorf("service: the directory %s (mode %04o), on the path of the homestead binary, which the service runs as root, lets group or others put another binary in its place: run chmod go-w on it, or install a binary kept elsewhere", dir, mode.Perm())
		}
		if dir == filepath.Dir(dir) {
			return nil
		}
	}
}

// checkRoot refuses command unless it runs as root, which alone may change
// the machine's services.
func checkRoot(command string) error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("service: homestead %s changes the machine's services, and must run as root: run it with sudo", command)
	}
	return nil
}

// run runs the system's command name with args, and returns an error that
// names it, with what it printed, if it fails.
func run(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("service: %s %s: %w: %s", name, strings.Join(args, " "), err, bytes.TrimSpace(out))
	}
	return nil
}

// systemdUnit is the systemd unit that runs `homestead daemon --data-dir
// dataDir`, with the binary at binaryPath, as root, from boot, after the
// network is up, and again five seconds after it stops, however it stopped.
// The pause keeps a daemon that fails as it starts from reaching systemd's
// start limit, after which systemd would stop restarting it.
func systemdUnit(binaryPath, dataDir string) string {
	return "# " + writtenBy + `
[Unit]
Description=Homestead cluster node
Wants=network-online.target
After=network-online.target

[Service]
User=root
ExecStart=` + systemdWord(binaryPath) + " daemon --data-dir " + systemdWord(dataDir) + `
Restart=always
RestartSec=5s

[Install]
WantedBy=multi-user.target
`
}

// systemdWord returns s as one word of a systemd command line, which systemd
// reads back as s: its specifiers (%) and variables ($) escaped, and quoted,
// if it holds a space, a quote, a backslash or a semicolon.
func systemdWord(s string) string {
	s = strings.NewReplacer("%", "%%", "$", "$$").Replace(s)
	if !strings.ContainsAny(s, " \t\"'\\;") {
		return s
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// launchdPlist is the launchd daemon that runs `homestead daemon --data-dir
// dataDir`, with the binary at binaryPath, as root, from boot, and again
// whenever it stops. Its output goes to logPath: launchd discards a daemon's
// output unless it is told where to write it.
func launchdPlist(binaryPath, dataDir string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- ` + writtenBy + ` -->
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + label + `</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + xmlText(binaryPath) + `</string>
		<string>daemon</string>
		<string>--data-dir</string>
		<string>` + xmlText(dataDir) + `</string>
	</array>
	<key>UserName</key>
	<string>root</string>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>` + logPath + `</string>
	<key>StandardErrorPath</key>
	<string>` + logPath + `</string>
</dict>
</plist>
`
}

// newsyslogEntry is the newsyslog entry that rotates logPath, the macOS
// daemon's log, with the system's own rotation: once it reaches 10 MiB, it
// is renamed, and five old logs are kept, uncompressed.
//
// launchd opened the log as the daemon's output when it started it, so the
// daemon writes on to the renamed log until it starts again: no process is
// signalled (N), and none could reopen the log. Compressing the renamed log
// would delete the file the daemon still writes.
func newsyslogEntry() string {
	return "# " + writtenBy + `
# newsyslog rotates the Homestead daemon's log once it reaches 10 MiB, and
# keeps five old logs. launchd writes the log, so no process is signalled.
# logfilename                [owner:group]  mode  count  size   when  flags
` + logPath + `  root:wheel     644   5      10240  *     N
`
}

// xmlText returns s escaped as XML character data.
func xmlText(s string) string {
	var b strings.Builder
	// xml.EscapeText fails only if its writer does; a strings.Builder never
	// does.
	if err := xml.EscapeText(&b, []byte(s)); err != nil {
		panic(err)
	}
	return b.String()
}
