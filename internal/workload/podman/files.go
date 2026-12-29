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
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/rootfix"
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

// unitName is the unit Quadlet makes of the file of the container name.
func unitName(name string) string { return filePrefix + name + ".service" }

const (
	// groupNetworkPrefix begins the name of each group's network.
	groupNetworkPrefix = "homestead-group-"
	// containerPrefix begins the name of each container in Podman, up to its
	// own name: Quadlet names a container "systemd-" and its unit.
	containerPrefix = "systemd-" + filePrefix
	// networkOfPrefix is Network= of a container that uses another's, up to
	// that one's name.
	networkOfPrefix = "container:" + containerPrefix
)

// storageUnitName is the storage-client's unit in the account's manager: its
// "_" keeps it apart from every container's, homestead-<name>.service.
const storageUnitName = "homestead_storage.service"

// storageUnit is the content of the storage-client's unit: binary, the
// homestead program, holding the mounts of the containers' folders on the
// node whose data directory is dataDir, with its mount points in the run
// directory runDir, all of which checkUnitPath passed.
// It is started once the client answers on its socket, which it tells
// systemd (Type=notify).
// systemd starts it again 2 seconds after it ends, however it ends, and it
// makes its files readable by the account alone. It has no [Install]: the
// engine starts it (StartStorageClient), as the first container with folders
// needs it.
func storageUnit(binary, dataDir, runDir string) []byte {
	return []byte(Header + "\n" +
		"[Unit]\n" +
		"Description=Homestead storage\n" +
		"\n" +
		"[Service]\n" +
		"Type=notify\n" +
		"ExecStart=" + binary + " storage-client --data-dir " + dataDir + " --run-dir " + runDir + "\n" +
		"Restart=always\n" +
		"RestartSec=2s\n" +
		"UMask=0077\n")
}

// clusterRegistryFile is the account's file that sends its Podman's pulls
// of the cluster's own images, by the name containers give them
// (registry.ClusterHost), to addr, this node's loopback port: plain HTTP,
// which Podman is told to take, on loopback alone. A file in the account's
// own registries.conf.d adds this one registry to the rest of Podman's
// configuration, and changes nothing else.
func clusterRegistryFile(addr string) []byte {
	return []byte(Header + "\n" +
		"[[registry]]\n" +
		"prefix = \"" + registry.ClusterHost + "\"\n" +
		"location = \"" + addr + "\"\n" +
		"insecure = true\n")
}

// mapClusterRegistry writes clusterRegistryFile of addr in the
// registries.conf.d of the account whose home is home, unless it holds that
// already: changed says whether it did (writeFileAt).
func mapClusterRegistry(home, addr string) (changed bool, err error) {
	return writeFileAt(filepath.Join(home, ".config", "containers", "registries.conf.d", "homestead-registry.conf"), clusterRegistryFile(addr))
}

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

// logRecordPath is the workload.LogRecord of the two, as JSON.
func logRecordPath(logDir, name string) string { return filepath.Join(logDir, name+".run") }

// render is the content of a container's file: the Header, then q, the
// stored quadlet, with each continued line written on one, so that every
// version of Podman reads in it what Homestead read (quadlet.OneLineEach),
// without the lines that decide when it starts (quadlet.WithoutIgnored) and
// those that name a secret file (quadlet.WithoutSecretFiles), and with the
// keys that only the engine sets:
// its own user namespace, and logs that the account can read, in dataDir, the
// container's own capped at a megabyte (Podman reads max-size=1mb as
// 1,000,000 bytes). It has TimeoutStartSec=900 in its [Service] section
// unless q sets one there (quadlet.WithDefault). q must pass quadlet.Allow.
// The Header ends with q's own line ending, as the lines added do: CRLF if
// q's first line ends so.
//
// Before it starts, the unit of a grouped container removes the container an
// unclean stop left, and with it those that use its network: Podman's
// --replace removes none that others depend on. A unit outside a group has no
// such line, so that it doesn't change, and restart, for nothing.
//
// The storage-client mounts the container's folders, in runDir: each Local
// folder is bound from its own mount point (nodefiles.MountPoint), and each
// Network folder from its share's mount point (nodefiles.ShareMountPoint),
// which every container on the node that uses the share binds, read-only for
// a read-only folder: no container may add the capability to remount it
// writable (quadlet.Allow). Each Cluster folder is a share of its own
// (records.ClusterShareID), which the client mounts from its copy in charge.
// A container with folders is bound to the storage-client's unit, and starts
// after it: a client that stops stops the container first. A restart job of
// the client's unit would restart the container too, so the engine stops and
// starts it instead (RestartStorageClient).
//
// Its secret files are written by binary, the homestead program
// (withSecretFiles).
//
// A container in a group is on the group's network, reached there by its
// own name; the unit makes the network first, if it isn't there, one that
// reaches no other group's. Its network has no lowest unprivileged port. One that
// uses another's network (NetworkOf) joins that container's instead, and is
// bound to its unit: it stops when that one does, and starts after it. The
// container's own Network= line is replaced.
//
// Each of devs, the AddDevice= values that give the container its devices,
// is a line of its own. A container with any has the device group, whose ID
// in the account's namespace is h, mapped in at devices.G (deviceUserNS),
// and its processes have G among their groups.
func render(s workload.Spec, binary, dataDir, runDir string, devs []string, h uint32) []byte {
	q, name := s.Quadlet, s.Name
	eol := "\n"
	if i := bytes.IndexByte(q, '\n'); i > 0 && q[i-1] == '\r' {
		eol = "\r\n"
	}
	dir := logDir(dataDir)
	userNS, podmanArgs := userNSAuto, "--log-opt=path="+containerLogPath(dir, name)+" --log-opt=max-size=1mb"
	if len(devs) > 0 {
		userNS, podmanArgs = deviceUserNS(h), podmanArgs+fmt.Sprintf(" --group-add=%d", devices.G)
	}
	if s.Group != "" && s.NetworkOf == "" {
		// Those that use this network are in other user namespaces, where
		// their root may not listen below the usual limit.
		podmanArgs += " --network-alias=" + name + " --sysctl=net.ipv4.ip_unprivileged_port_start=0"
	}
	file := quadlet.WithoutSecretFiles(quadlet.WithoutIgnored(quadlet.OneLineEach(q)))
	file = quadlet.WithKey(file, "Container", "UserNS", userNS)
	file = quadlet.WithKey(file, "Container", "LogDriver", "k8s-file")
	file = quadlet.WithKey(file, "Container", "PodmanArgs", podmanArgs)
	file = quadlet.WithKey(file, "Service", "StandardOutput", "append:"+runLogPath(dir, name))
	file = quadlet.WithKey(file, "Service", "StandardError", "append:"+runLogPath(dir, name))
	for _, p := range s.Local {
		file = quadlet.WithLine(file, "Container", "Volume", nodefiles.MountPoint(runDir, name, p)+":"+p)
	}
	for _, r := range s.Network {
		volume := nodefiles.ShareMountPoint(runDir, r.Share) + ":" + r.Path
		if r.ReadOnly {
			volume += ":ro"
		}
		file = quadlet.WithLine(file, "Container", "Volume", volume)
	}
	for _, p := range s.Cluster {
		file = quadlet.WithLine(file, "Container", "Volume", nodefiles.ShareMountPoint(runDir, records.ClusterShareID(name, p).String())+":"+p)
	}
	if len(s.Folders()) > 0 {
		file = quadlet.WithLine(file, "Unit", "BindsTo", storageUnitName)
		file = quadlet.WithLine(file, "Unit", "After", storageUnitName)
	}
	if s.Group != "" {
		file = quadlet.WithLine(file, "Service", "ExecStartPre", "/usr/bin/podman rm --force --depend --ignore "+containerPrefix+name)
	}
	switch {
	case s.NetworkOf != "":
		file = quadlet.WithKey(file, "Container", "Network", networkOfPrefix+s.NetworkOf)
		file = quadlet.WithLine(file, "Unit", "BindsTo", unitName(s.NetworkOf))
		file = quadlet.WithLine(file, "Unit", "After", unitName(s.NetworkOf))
	case s.Group != "":
		network := groupNetworkPrefix + s.Group
		file = quadlet.WithKey(file, "Container", "Network", network)
		file = quadlet.WithLine(file, "Service", "ExecStartPre", "/usr/bin/podman network create --ignore --opt isolate=true "+network)
	}
	file = withSecretFiles(file, s, binary, dataDir, runDir)
	for _, d := range devs {
		file = quadlet.WithLine(file, "Container", "AddDevice", d)
	}
	return append([]byte(Header+eol), quadlet.WithDefault(file, "Service", "TimeoutStartSec", startTimeout)...)
}

// withSecretFiles returns file, the unit of s, with the lines that give the
// container its secret files. systemd makes its folder of them, in RAM, as
// the unit starts, and deletes it as the unit stops (RuntimeDirectory=),
// while the definition it has loaded then still names it; the engine deletes
// it where that one doesn't (removeSecretFiles).
// Before the container starts, binary writes each file into it
// (homestead secret-file), by asking the daemon whose data directory is
// dataDir; Podman then binds the file, read-only, at its path, owned by the
// user the container runs as (U). A file's name holds its Podman secret's
// name, which changes with its value: so does the unit, and the container
// starts again with the new value. The paths and names hold no white space
// and no "%" (New, by checkUnitPath; secretname.Check), which systemd would
// read.
func withSecretFiles(file []byte, s workload.Spec, binary, dataDir, runDir string) []byte {
	dir := nodefiles.SecretsDir(runDir, s.Name)
	n := 0
	for _, use := range s.Secrets {
		if !use.File {
			continue
		}
		if n == 0 {
			file = quadlet.WithKey(file, "Service", "RuntimeDirectory", nodefiles.SecretsRuntimeDirectory(s.Name))
			file = quadlet.WithKey(file, "Service", "RuntimeDirectoryMode", "0700")
		}
		path := filepath.Join(dir, fmt.Sprintf("%d-%s", n, workload.PodmanSecretName(use.Name, use.ValueID)))
		file = quadlet.WithLine(file, "Service", "ExecStartPre",
			fmt.Sprintf("%s secret-file --data-dir %s %s %s %04o", binary, dataDir, use.Name, path, use.Mode))
		file = quadlet.WithLine(file, "Container", "Volume", path+":"+use.Target+":ro,U")
		n++
	}
	return file
}

const (
	// containerIDs is the size of a container's user namespace: the IDs
	// 0-65535 a Linux image expects, nobody (65534) and nogroup included.
	// Without a size Podman estimates one from the image and gives most
	// 1024 IDs, so anything that switches to nobody or nogroup fails. The
	// account's sub-ID range, subIDCount, is 64 times this: at most 64
	// containers on a node.
	containerIDs = 65536
)

// userNSAuto is the user namespace of a container without devices.
var userNSAuto = fmt.Sprintf("auto:size=%d", containerIDs)

// deviceUserNS is the user namespace of a container that holds the device
// group, whose ID in the account's namespace is h: Podman's own range of
// containerIDs, with h at devices.G.
func deviceUserNS(h uint32) string {
	return fmt.Sprintf("auto:size=%d,gidmapping=%d:%d:1", containerIDs, devices.G, h)
}

// fileNeeds says what the file of the container name in dir needs that only the
// node's list gives, and whose network it uses: folders, if it binds the
// container to the storage-client's unit, as render does for one with folders,
// and secrets, if it names any, or has secret files, whose folder render has
// systemd make: secret-file asks the daemon, which answers only once it has the
// list. A missing file needs nothing; one Homestead did not write is a
// foreignFileError, and not read.
func fileNeeds(dir, name string) (workload.Needs, error) {
	file, err := readOwnFile(dir, name)
	if err != nil {
		return workload.Needs{}, err
	}
	folders, err := quadlet.HasLine(file, "Unit", "BindsTo", storageUnitName)
	if err != nil {
		return workload.Needs{}, fmt.Errorf("read %s: %w", fileName(name), err)
	}
	secrets, err := quadlet.NamesSecret(file)
	if err != nil {
		return workload.Needs{}, fmt.Errorf("read %s: %w", fileName(name), err)
	}
	secretFiles, err := namesSecretFolder(file, name)
	if err != nil {
		return workload.Needs{}, err
	}
	networks, err := quadlet.Values(file, "Container", "Network")
	if err != nil {
		return workload.Needs{}, fmt.Errorf("read %s: %w", fileName(name), err)
	}
	needs := workload.Needs{Folders: folders, Secrets: secrets || secretFiles}
	for _, network := range networks {
		if of, ok := strings.CutPrefix(network, networkOfPrefix); ok {
			needs.NetworkOf = of
		}
	}
	return needs, nil
}

// readOwnFile returns the content of the container name's file in dir, none
// if there is no file. One Homestead did not write is a foreignFileError, and
// not read.
func readOwnFile(dir, name string) ([]byte, error) {
	path := filepath.Join(dir, fileName(name))
	exists, err := ownFile(path)
	if err != nil || !exists {
		return nil, err
	}
	file, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", fileName(name), err)
	}
	return file, nil
}

// namesSecretFolder reports whether file, the container name's, has systemd
// make its folder of secret files (withSecretFiles), and so delete it.
func namesSecretFolder(file []byte, name string) (bool, error) {
	names, err := quadlet.HasLine(file, "Service", "RuntimeDirectory", nodefiles.SecretsRuntimeDirectory(name))
	if err != nil {
		return false, fmt.Errorf("read %s: %w", fileName(name), err)
	}
	return names, nil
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

// writeFile writes homestead-<name>.container in dir (writeFileAt).
func writeFile(dir, name string, content []byte) (changed bool, err error) {
	return writeFileAt(filepath.Join(dir, fileName(name)), content)
}

// writeContainer is writeFile for s, whose file is content: before that
// takes the place of the one there, it marks the record of s's logs in
// logDir, if it should be (mixLogs).
func writeContainer(dir, logDir string, s workload.Spec, content []byte) (changed bool, err error) {
	exists, same, err := compareFile(filepath.Join(dir, fileName(s.Name)), content)
	if err != nil || same {
		return false, err
	}
	if err := mixLogs(logDir, s, exists); err != nil {
		return false, err
	}
	return writeFile(dir, s.Name, content)
}

// writeFileAt writes the file at path, creating its directory if it is
// missing, 0700, atomically and readable by its owner alone: environment
// values may be private. changed is false if the file held content already. A
// file that Homestead did not write is not touched.
func writeFileAt(path string, content []byte) (changed bool, err error) {
	_, same, err := compareFile(path, content)
	if err != nil || same {
		return false, err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, fmt.Errorf("create %s: %w", dir, err)
	}
	return true, replaceFile(path, content)
}

// compareFile says whether there is a file at path, which must be
// Homestead's, and whether it holds content.
func compareFile(path string, content []byte) (exists, same bool, err error) {
	exists, err = ownFile(path)
	if err != nil || !exists {
		return exists, false, err
	}
	have, err := os.ReadFile(path)
	if err != nil {
		return true, false, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	return true, string(have) == string(content), nil
}

// replaceFile puts content at path atomically, readable by its owner alone.
func replaceFile(path string, content []byte) error {
	dir, file := filepath.Dir(path), filepath.Base(path)
	tmp, err := os.CreateTemp(dir, ".homestead-*.tmp") // mode 0600
	if err != nil {
		return fmt.Errorf("write %s: %w", file, err)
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
		return fmt.Errorf("write %s: %w", file, werr)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write %s: %w", file, err)
	}
	return nil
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

// minMajor and minMinor are the oldest Podman that Homestead runs: Quadlet
// has UserNS= and LogDriver= from 4.5, and 4.9 is the oldest tested.
const (
	minMajor = 4
	minMinor = 9
)

// macMinMajor and macMinMinor are the oldest Podman a Mac runs the services
// container with, in its Podman machine: 5.0, whose machines this build's
// commands drive.
const (
	macMinMajor = 5
	macMinMinor = 0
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
// running `podman --version` and the content of /etc/os-release. A run that
// outlived its limit, a *limitError, says so, with the limit.
func podmanCheck(out string, runErr error, osRelease []byte) doctor.Check {
	if errors.Is(runErr, exec.ErrNotFound) {
		c := doctor.Check{Name: doctor.PodmanCheck, Found: notInstalled, Fix: installFix(minMajor, minMinor)}
		if _, ok := rootfix.InstallCommands(osRelease, rootfix.Podman); ok {
			c.Fix = doctor.FixCommand
		}
		return c
	}
	return versionCheck(out, runErr, minMajor, minMinor)
}

// macPodmanCheck is a Mac's Doctor check of Podman, from the output and the
// error of running rootfix.MacPodmanPath --version: the Podman of Podman's
// own installer, which homestead fix installs. A Mac runs no container of
// its own, so a failure holds none back: it keeps the node a worker only
// (doctor.PodmanCheck).
func macPodmanCheck(out string, runErr error) doctor.Check {
	if errors.Is(runErr, fs.ErrNotExist) {
		return doctor.Check{Name: doctor.PodmanCheck, Found: notInstalled, Fix: doctor.FixCommand, Contained: true}
	}
	c := versionCheck(out, runErr, macMinMajor, macMinMinor)
	c.Contained = !c.OK
	return c
}

// notInstalled is what the Podman check finds on a node without it.
const notInstalled = "not installed"

// installFix is the fix of a node with no Podman of major.minor or later
// that homestead fix can install: a person does.
func installFix(major, minor int) string {
	return fmt.Sprintf("manually install Podman %d.%d+", major, minor)
}

// versionCheck is a Podman check from the output and the error of a run of
// `podman --version`, which passes for major.minor or later. A run that
// outlived its limit, a *limitError, says so, with the limit.
func versionCheck(out string, runErr error, major, minor int) doctor.Check {
	c := doctor.Check{Name: doctor.PodmanCheck}
	if runErr != nil {
		c.Found = "podman --version failed: " + runErr.Error()
		if _, slow := errors.AsType[*limitError](runErr); slow {
			c.Found = "podman --version " + runErr.Error()
		}
		c.Fix = "run podman --version on this node to see why it fails"
		return c
	}
	gotMajor, gotMinor, patch, err := parsePodmanVersion(out)
	if err != nil {
		c.Found = err.Error()
		c.Fix = installFix(major, minor)
		return c
	}
	c.Found = fmt.Sprintf("%d.%d.%d", gotMajor, gotMinor, patch)
	if gotMajor < major || (gotMajor == major && gotMinor < minor) {
		c.Fix = installFix(major, minor)
		return c
	}
	c.OK = true
	return c
}
