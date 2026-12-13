package cli

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/hostfolder"
	"github.com/szatmary/homestead/internal/nodefiles"
)

const (
	debian12 = "ID=debian\nVERSION_ID=\"12\"\n"
	debian13 = "ID=debian\nVERSION_ID=\"13\"\n"
)

// machine is the machine that a test runs homestead fix on.
type machine struct {
	files    map[string]string  // by path; /etc/group, unless given here, holds the device group, 990
	links    map[string]string  // the symlinks, by path: where each leads
	acls     map[string][]byte  // the ACLs of device nodes, by path
	shares   []*pb.DeviceRecord // what the daemon lists as the shares its containers use
	programs []string           // the programs on the PATH
	// folders is what each of the daemon's ShareFolders calls lists, in
	// turn; the folders are the share folders the fix looks at: where each
	// leads, by path, when elsewhere, those the rule of a share's folder
	// refuses, and how, those whose filesystem keeps no ACLs, and who owns
	// each, by path, the account and group; account owns the daemon's
	// socket: homestead, unless given.
	folders [][]*pb.LocalShareFolder
	account string
	leadsTo map[string]string
	refused map[string]error
	noACLs  []string
	owners  map[string][2]string
	fsys    fstest.MapFS // its root: files and links, as setUp makes it, and the files fix writes
	ran     []string     // the files written, as "write PATH", and the commands run, as shown, in order
	failing string       // the command, as shown, that fails
}

func (m *machine) setUp(u *user, root, terminal bool) {
	u.env.Linux, u.env.Root, u.env.IsTerminal = true, root, terminal
	m.fsys = fstest.MapFS{"etc/group": {Data: []byte("root:x:0:\nhomestead-devices:x:990:\n")}}
	for path, text := range m.files {
		m.fsys[strings.TrimPrefix(path, "/")] = &fstest.MapFile{Data: []byte(text)}
	}
	for path, target := range m.links {
		m.fsys[strings.TrimPrefix(path, "/")] = &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte(target)}
	}
	u.env.FS = m.fsys
	u.env.ACL = func(path string) ([]byte, error) { return m.acls[path], nil }
	u.env.WriteFile = func(path string, text []byte, mode fs.FileMode) error {
		m.ran = append(m.ran, "write "+path)
		m.fsys[strings.TrimPrefix(path, "/")] = &fstest.MapFile{Data: text, Mode: mode}
		return nil
	}
	u.env.LookPath = func(program string) (string, error) {
		for _, p := range m.programs {
			if p == program {
				return "/usr/bin/" + p, nil
			}
		}
		return "", errors.New("not found")
	}
	u.env.Resolve = func(path string) (string, error) {
		if to, ok := m.leadsTo[path]; ok {
			return to, nil
		}
		return path, nil
	}
	u.env.CheckFolder = func(path string, ownDirs []string) error {
		if !slices.Equal(ownDirs, nodefiles.OwnDirs(u.env.DataDir)) {
			return fmt.Errorf("checked with the own directories %q", ownDirs)
		}
		return m.refused[path]
	}
	u.env.ACLs = func(path string) (bool, error) { return !slices.Contains(m.noACLs, path), nil }
	u.env.Owner = func(path string) (string, string, error) {
		if path == nodefiles.SocketPath(u.env.DataDir) {
			return cmp.Or(m.account, "homestead"), "", nil
		}
		o, ok := m.owners[path]
		if !ok {
			return "", "", fmt.Errorf("no owner known of %s", path)
		}
		return o[0], o[1], nil
	}
	u.env.Run = func(_ context.Context, args []string, out io.Writer) error {
		shown := strings.Join(args, " ")
		m.ran = append(m.ran, shown)
		fmt.Fprintf(out, "output of %s\n", args[0])
		if shown == m.failing {
			return errors.New("exit status 100")
		}
		return nil
	}
}

const (
	osRelease = "/etc/os-release"
	portStart = "/proc/sys/net/ipv4/ip_unprivileged_port_start"
)

var (
	installPodman  = []string{"apt-get update", "env DEBIAN_FRONTEND=noninteractive apt-get install -y podman"}
	installUidmap  = []string{"apt-get update", "env DEBIAN_FRONTEND=noninteractive apt-get install -y uidmap"}
	lowerPort80    = []string{"sh -c printf 'net.ipv4.ip_unprivileged_port_start = 80\\n' > /etc/sysctl.d/60-homestead.conf", "sysctl -w net.ipv4.ip_unprivileged_port_start=80"}
	everythingHere = func() *machine {
		return &machine{files: map[string]string{osRelease: debian13, portStart: "1024\n"}, programs: []string{"podman", "newuidmap", "/usr/bin/setfacl"}}
	}
)

func fixUser(t *testing.T, m *machine, ports []uint32, root, terminal bool) *user {
	u := userOn(t, stubDaemon(t, stubLocal{ports: ports, shares: m.shares, folders: m.folders, foldersCalls: new(atomic.Int32)}))
	m.setUp(u, root, terminal)
	return u
}

// link adds to m a symlink at path, which leads to target.
func (m *machine) link(path, target string) {
	if m.links == nil {
		m.links = map[string]string{}
	}
	m.links[path] = target
}

// gpuDir is the directory under /sys/devices of the Intel GPU that withGPU
// adds, and gpuShare the daemon's share of it.
const gpuDir = "pci0000:00/0000:00:02.0"

var gpuShare = &pb.DeviceRecord{Name: "gpu", NodeId: "00000000-0000-4000-8000-00000000000a", Path: gpuDir, Many: true}

// withGPU adds an Intel GPU to m's sysfs, with its render node,
// /dev/dri/renderD128.
func (m *machine) withGPU() *machine {
	const dir, node = "/sys/devices/" + gpuDir, "/sys/devices/" + gpuDir + "/drm/renderD128"
	m.link("/sys/dev/char/226:128", node)
	m.link(node+"/subsystem", "/sys/class/drm")
	m.link(node+"/device", dir)
	m.link(dir+"/subsystem", "/sys/bus/pci")
	m.files[node+"/uevent"] = "DEVNAME=dri/renderD128\n"
	m.files[dir+"/vendor"] = "0x8086\n"
	m.files[dir+"/device"] = "0x3184\n"
	return m
}

// diskDir is the directory under /sys/devices of the disk that withDisk
// adds.
const diskDir = "pci0000:00/0000:00:17.0/ata1/host0/target0:0:0/0:0:0:0/block/sda"

// withDisk adds a disk to m's sysfs, /dev/sda.
func (m *machine) withDisk() *machine {
	const dir = "/sys/devices/" + diskDir
	m.link("/sys/dev/block/8:0", dir)
	m.link(dir+"/subsystem", "/sys/class/block")
	m.files[dir+"/uevent"] = "DEVNAME=sda\nDEVTYPE=disk\n"
	return m
}

// grantedACL is the ACL of a node that gives the device group, 990, read and
// write.
func grantedACL() []byte {
	acl := binary.LittleEndian.AppendUint32(nil, 2)   // the version
	acl = binary.LittleEndian.AppendUint16(acl, 0x08) // a named group's entry
	acl = binary.LittleEndian.AppendUint16(acl, 6)    // read and write
	return binary.LittleEndian.AppendUint32(acl, 990)
}

const rulesFile = "etc/udev/rules.d/70-homestead-devices.rules"

// The fix gives a shared GPU's render node the device group's entry: it says
// so, shows the rules file it writes and the commands, and once agreed to,
// writes the file, root's and 0644, before udev reads it again. Run again,
// with the entry there, it has nothing to do, and says so alone.
func TestFixDevices(t *testing.T) {
	m := everythingHere().withGPU()
	m.shares = []*pb.DeviceRecord{gpuShare}
	u := fixUser(t, m, nil, true, true)
	r := u.run("y\n", "fix")
	const give = "Devices: gpu: give Homestead's containers the Intel GPU (pci0000:00/0000:00:02.0)\n"
	want := give +
		"Devices: rules for gpu\n" +
		"  write /etc/udev/rules.d/70-homestead-devices.rules\n" +
		"  udevadm control --reload\n" +
		"  udevadm trigger --action=change --parent-match=/sys/devices/pci0000:00/0000:00:02.0\n" +
		"Run these? [y/N] "
	if r.code != 0 || !strings.HasPrefix(r.stdout, want) {
		t.Errorf("homestead fix = %v, want exit 0 starting %q", r, want)
	}
	wantRan := []string{
		"write /etc/udev/rules.d/70-homestead-devices.rules",
		"udevadm control --reload",
		"udevadm trigger --action=change --parent-match=/sys/devices/pci0000:00/0000:00:02.0",
	}
	if !slices.Equal(m.ran, wantRan) {
		t.Errorf("ran %q, want %q in order", m.ran, wantRan)
	}
	rules := m.fsys[rulesFile]
	if rules == nil || rules.Mode != 0o644 || !strings.Contains(string(rules.Data), `DEVPATH=="/devices/`+gpuDir+`|/devices/`+gpuDir+`/*", RUN+="/usr/bin/setfacl -m g:homestead-devices:rw $devnode"`) {
		t.Fatalf("the rules file is %+v, want the GPU's rule, 0644", rules)
	}

	m.ran = nil
	m.acls = map[string][]byte{"/dev/dri/renderD128": grantedACL()}
	if r := u.run("", "fix"); r.code != 0 || r.stdout != nothingToFix+"\n" || len(m.ran) != 0 {
		t.Errorf("homestead fix, again = %v, ran %q; want exit 0, saying %q alone, nothing run", r, m.ran, nothingToFix)
	}
}

// Once a share is gone, the fix takes back the entry it gave, in a few words,
// and says nothing of shares. Its entry is the node's only named one, so the
// whole ACL goes, mask included.
func TestFixDevicesRevokes(t *testing.T) {
	m := everythingHere().withGPU()
	m.acls = map[string][]byte{"/dev/dri/renderD128": grantedACL()}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	want := "Devices: access left on devices no longer in containers\n" +
		"  udevadm control --reload\n" +
		"  setfacl -b /dev/dri/renderD128\n" +
		"Run these? [y/N] "
	if r.code != 0 || !strings.HasPrefix(r.stdout, want) {
		t.Errorf("homestead fix = %v, want exit 0 starting %q", r, want)
	}
}

// What a daemon asks for that this machine refuses gets no rule: a disk, by
// what the fix reads itself, and a serial number with a quote in it, which
// is not echoed. The fix says why for each, and gives the rest.
func TestFixDevicesRefused(t *testing.T) {
	m := everythingHere().withGPU().withDisk()
	m.shares = []*pb.DeviceRecord{
		gpuShare,
		{Name: "disk", NodeId: gpuShare.NodeId, Path: diskDir},
		{Name: "sdr", NodeId: gpuShare.NodeId, Vendor: "0bda", Product: "2838", Serial: `0001"`},
	}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	wantIn(t, "the output", r.stdout,
		"Devices: a device the daemon sent: sdr: a bad serial number\n",
		"Devices: disk: can't be used in containers: a disk\n",
		"Devices: gpu: give Homestead's containers the Intel GPU",
	)
	if r.code != 0 || strings.Contains(r.stdout, `0001"`) {
		t.Errorf("homestead fix = %v, want exit 0, the serial number not shown", r)
	}
	rules := m.fsys[rulesFile]
	if rules == nil || !strings.Contains(string(rules.Data), "# gpu\n") {
		t.Fatalf("the rules file is %+v, want the GPU's rule", rules)
	}
	for _, refused := range []string{"disk", "sda", "0bda", "0001"} {
		if strings.Contains(string(rules.Data), refused) {
			t.Errorf("the rules file holds %q:\n%s", refused, rules.Data)
		}
	}
}

// A machine without the device group is set up again by install, which makes
// it: the fix says so, and runs nothing for devices.
func TestFixNamesAMissingDeviceGroup(t *testing.T) {
	m := everythingHere().withGPU()
	m.files["/etc/group"] = "root:x:0:\n"
	m.shares = []*pb.DeviceRecord{gpuShare}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	if want := "Devices: no group homestead-devices\n  sudo homestead install\n"; r.code != 1 || r.stdout != want || len(m.ran) != 0 {
		t.Errorf("homestead fix = %v, ran %q; want exit 1 printing %q, nothing run", r, m.ran, want)
	}
}

// A daemon that has no list of its containers yet answers Devices with
// Unavailable: the fix says so, and takes back nothing, though the GPU here
// has the device group's entry, which an empty list would revoke.
func TestFixWaitsForTheDaemonsList(t *testing.T) {
	m := everythingHere().withGPU()
	m.acls = map[string][]byte{"/dev/dri/renderD128": grantedACL()}
	u := userOn(t, stubDaemon(t, stubLocal{devicesErr: connect.NewError(connect.CodeUnavailable, "no list of containers yet")}))
	m.setUp(u, true, true)
	r := u.run("y\n", "fix")
	if want := "This machine's daemon didn't list its devices (unavailable), so none are fixed.\n" + nothingToFix + "\n"; r.code != 0 || r.stdout != want || len(m.ran) != 0 {
		t.Errorf("homestead fix = %v, ran %q; want exit 0 printing %q, nothing run", r, m.ran, want)
	}
}

func TestFixNeedsRoot(t *testing.T) {
	m := everythingHere()
	r := fixUser(t, m, nil, false, true).run("", "fix")
	if r.code != 1 || r.stderr != "homestead: homestead fix needs root: run sudo homestead fix\n" || r.stdout != "" {
		t.Errorf("homestead fix as an ordinary user = %v, want exit 1 saying it needs root", r)
	}
}

// On a system that is not Linux, nothing that fix knows of can be wrong: it
// looks at nothing.
func TestFixOnASystemThatIsNotLinux(t *testing.T) {
	m := &machine{} // nothing installed, no os-release
	u := fixUser(t, m, []uint32{80}, true, true)
	u.env.Linux = false
	r := u.run("y\n", "fix")
	if r.code != 0 || r.stdout != "Nothing to fix on this machine.\n" || len(m.ran) != 0 {
		t.Errorf("homestead fix = %v, ran %q; want exit 0, only that nothing is to fix", r, m.ran)
	}
}

// A Linux with no /etc/os-release is a system fix has no command for, as in
// the Doctor.
func TestFixOnAnUnknownLinux(t *testing.T) {
	m := &machine{files: map[string]string{portStart: "1024\n"}, programs: []string{"newuidmap"}}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	want := "Podman: podman is not installed\n  no command for this system: install it yourself\n"
	if r.code != 1 || r.stdout != want || len(m.ran) != 0 {
		t.Errorf("homestead fix = %v, ran %q; want exit 1 printing %q", r, m.ran, want)
	}
}

func TestFixWithNothingToFix(t *testing.T) {
	m := everythingHere()
	r := fixUser(t, m, []uint32{8088}, true, true).run("", "fix")
	if r.code != 0 || r.stdout != "Nothing to fix on this machine.\n" || len(m.ran) != 0 {
		t.Errorf("homestead fix = %v, ran %q; want exit 0, only that nothing is to fix, nothing run", r, m.ran)
	}
}

func TestFixShowsThenRunsTheCommandsOnYes(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian13, portStart: "1024\n"}, programs: []string{"newuidmap"}}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	want := "Podman: podman is not installed\n  apt-get update\n  env DEBIAN_FRONTEND=noninteractive apt-get install -y podman\nRun these? [y/N] "
	if r.code != 0 || !strings.HasPrefix(r.stdout, want) {
		t.Errorf("homestead fix = %v, want exit 0 starting %q", r, want)
	}
	if strings.Join(m.ran, "|") != strings.Join(installPodman, "|") {
		t.Errorf("ran %q, want %q in order", m.ran, installPodman)
	}
	wantIn(t, "the output", r.stdout, "output of apt-get", "output of env")
}

func TestFixRunsNothingOnNo(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian13}, programs: []string{"newuidmap"}}
	for _, answer := range []string{"n\n", "\n", ""} {
		m.ran = nil
		r := fixUser(t, m, nil, true, true).run(answer, "fix")
		if len(m.ran) != 0 || r.code == 2 {
			t.Errorf("answered %q: %v, ran %q; want nothing run", answer, r, m.ran)
		}
	}
}

func TestFixRunsNothingWithNoTerminal(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian13}, programs: []string{"newuidmap"}}
	r := fixUser(t, m, nil, true, false).run("y\n", "fix")
	if r.code != 1 || len(m.ran) != 0 || !strings.HasSuffix(r.stdout, "No terminal to confirm on, so nothing was run.\n") || r.stderr != "" {
		t.Errorf("homestead fix = %v, ran %q; want exit 1, nothing run, saying there is no terminal", r, m.ran)
	}
	wantIn(t, "the output", r.stdout, "apt-get install -y podman")
}

func TestFixLowersTheLowestLowPort(t *testing.T) {
	m := everythingHere()
	r := fixUser(t, m, []uint32{8088, 443, 80}, true, true).run("y\n", "fix")
	if r.code != 0 || strings.Join(m.ran, "|") != strings.Join(lowerPort80, "|") {
		t.Errorf("homestead fix = %v, ran %q; want the two commands for port 80", r, m.ran)
	}
	wantIn(t, "the output", r.stdout, "Low ports: port 80 is below 1024, the lowest a process without root may listen on; the change applies to every account\n")
}

// A limit someone raised above 1024 leaves ports that fix may not lower it to:
// it says so, and runs the other fixes.
func TestFixSkipsAPortAbove1023(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian13, portStart: "2000\n"}, programs: []string{"newuidmap"}}
	r := fixUser(t, m, []uint32{1500, 8088}, true, true).run("y\n", "fix")
	if r.code != 0 || strings.Join(m.ran, "|") != strings.Join(installPodman, "|") {
		t.Errorf("homestead fix = %v, ran %q; want the Podman fix run", r, m.ran)
	}
	wantIn(t, "the output", r.stdout, "Low ports: port 1500 is below 2000, the lowest a process without root may listen on; the change applies to every account\n  above 1023: lower the limit yourself\n")
}

func TestFixLeavesPortsAboveTheStartAlone(t *testing.T) {
	m := everythingHere()
	m.files[portStart] = "80\n"
	r := fixUser(t, m, []uint32{80, 8088}, true, true).run("", "fix")
	if r.stdout != "Nothing to fix on this machine.\n" {
		t.Errorf("homestead fix = %v, want nothing to fix", r)
	}
}

func TestFixRefusesAPortThatIsNoPort(t *testing.T) {
	for _, port := range []uint32{0, 65536, 70000, 65616} {
		m := everythingHere()
		r := fixUser(t, m, []uint32{8088, port}, true, true).run("y\n", "fix")
		if r.code != 1 || !strings.Contains(r.stderr, fmt.Sprintf("the port %d, which is not from 1 to 65535", port)) || len(m.ran) != 0 {
			t.Errorf("port %d: %v, ran %q; want an error naming it, nothing run", port, r, m.ran)
		}
	}
}

func TestFixGoesOnWhenTheDaemonDoesNotAnswer(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian13}, programs: []string{"newuidmap"}}
	u := userOn(t, shortDir(t)) // no daemon
	m.setUp(u, true, true)
	r := u.run("y\n", "fix")
	wantIn(t, "the output", r.stdout,
		"This machine's daemon didn't list its containers' ports (\"unavailable: dial unix ", "\"), so they aren't checked.\n",
		"This machine's daemon didn't list its devices (\"unavailable: dial unix ", "\"), so none are fixed.\n",
		"apt-get install -y podman")
	if r.code != 0 || strings.Join(m.ran, "|") != strings.Join(installPodman, "|") {
		t.Errorf("homestead fix = %v, ran %q; want the package fix run", r, m.ran)
	}
}

// A daemon's answer that is an error shows as its code alone: its text is not
// for root's terminal.
func TestFixShowsOnlyTheCodeOfTheDaemonsError(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian13}, programs: []string{"newuidmap"}}
	u := userOn(t, stubDaemon(t, stubLocal{
		portsErr:   connect.NewError(connect.CodeInternal, "\x1b]0;owned\x07 text"),
		devicesErr: connect.NewError(connect.CodeFailedPrecondition, "\x1b]0;owned\x07 text"),
	}))
	m.setUp(u, true, true)
	r := u.run("y\n", "fix")
	wantIn(t, "the output", r.stdout,
		"This machine's daemon didn't list its containers' ports (internal), so they aren't checked.\n",
		"This machine's daemon didn't list its devices (failed_precondition), so none are fixed.\n")
	if strings.Contains(r.stdout, "owned") || r.code != 0 {
		t.Errorf("homestead fix = %v; want the code alone, and the package fix run", r)
	}
}

func TestFixStopsAtTheFirstFailure(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian13}, failing: "apt-get update"}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	if r.code != 1 || len(m.ran) != 1 || !strings.Contains(r.stderr, "apt-get update failed: exit status 100") {
		t.Errorf("homestead fix = %v, ran %q; want exit 1 naming the first command, the rest not run", r, m.ran)
	}
}

func TestFixOffersUidmapToo(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian13}, programs: []string{"podman"}}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	if r.code != 0 || strings.Join(m.ran, "|") != strings.Join(installUidmap, "|") {
		t.Errorf("homestead fix = %v, ran %q; want uidmap installed", r, m.ran)
	}
	wantIn(t, "the output", r.stdout, "User namespaces: newuidmap is not installed")
}

// A missing package that rootfix has no command for is shown, with no
// command, and nothing is asked or run for it; the fixes that have commands
// still are.
func TestFixSaysWhenItHasNoCommand(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian12}, programs: []string{"newuidmap"}}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	want := "Podman: podman is not installed\n  no command for this system: install it yourself\n"
	if r.code != 1 || r.stdout != want || len(m.ran) != 0 || r.stderr != "" {
		t.Errorf("homestead fix = %v, ran %q; want exit 1 printing %q, nothing asked or run", r, m.ran, want)
	}
}

func TestFixRunsTheOthersWhenOneHasNoCommand(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian12, portStart: "1024\n"}, programs: []string{"newuidmap"}}
	r := fixUser(t, m, []uint32{80}, true, true).run("y\n", "fix")
	if r.code != 0 || strings.Join(m.ran, "|") != strings.Join(lowerPort80, "|") {
		t.Errorf("homestead fix = %v, ran %q; want the port fix run, and Podman's shown with no command", r, m.ran)
	}
	wantIn(t, "the output", r.stdout, "Podman: podman is not installed\n  no command for this system: install it yourself\n", "Run these? [y/N] ")
}

const (
	cantWrite      = pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_WRITE
	fullDiskAccess = pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_FULL_DISK_ACCESS
)

// mountinfo is /proc/self/mountinfo of a machine with a disk at /, a ZFS
// dataset with ACLs off at /tank/media, and a FAT disk at /mnt/card.
const mountinfo = `22 1 179:2 / / rw,noatime shared:1 - ext4 /dev/mmcblk0p2 rw
31 22 0:41 / /tank/media rw,relatime shared:13 - zfs tank/media rw,xattr,noacl
33 22 8:1 / /mnt/card rw,relatime shared:15 - vfat /dev/sda1 rw
`

// sharesHere is a Linux machine with all Homestead needs, whose daemon
// lists the folders of its writable shares: films, which Homestead can
// write in, and media, which it can't, both on the disk at /.
func sharesHere() *machine {
	m := everythingHere()
	m.programs = append(m.programs, "setfacl")
	m.files["/proc/self/mountinfo"] = mountinfo
	m.owners = map[string][2]string{"/srv/media": {"media", "users"}}
	m.folders = [][]*pb.LocalShareFolder{
		{{Path: "/srv/films"}, {Path: "/srv/media", Problem: cantWrite}},
		{{Path: "/srv/films"}, {Path: "/srv/media"}},
	}
	return m
}

var grantMedia = []string{
	"setfacl -R -P -m u:homestead:rwX /srv/media",
	"setfacl -R -P -d -m u:homestead:rwX,u:media:rwX,g:users:rwX /srv/media",
}

// The fix gives the homestead account write access to the share folder it
// can't write in: it shows the folder and the commands, which give the
// folder's owner and group the same on what is made there, asks, runs
// them, and has the daemon check the folder again, which it says. The
// folder Homestead can write in is left alone.
func TestFixShareFolders(t *testing.T) {
	m := sharesHere()
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	want := "Share folders: Homestead can't write /srv/media\n" +
		"  setfacl -R -P -m u:homestead:rwX /srv/media\n" +
		"  setfacl -R -P -d -m 'u:homestead:rwX,u:media:rwX,g:users:rwX' /srv/media\n" +
		"Give Homestead write access to these? [y/N] " +
		"output of setfacl\noutput of setfacl\n" +
		"Share folders: /srv/media: Homestead can write there now\n"
	if r.code != 0 || r.stdout != want {
		t.Errorf("homestead fix = %v, want exit 0 printing %q", r, want)
	}
	if !slices.Equal(m.ran, grantMedia) {
		t.Errorf("ran %q, want %q in order", m.ran, grantMedia)
	}
}

// --yes gives the access without asking, with no terminal to ask on; the
// other fixes run at once too. Without it, an answer that isn't yes runs
// nothing.
func TestFixShareFoldersYes(t *testing.T) {
	m := sharesHere()
	m.programs = []string{"newuidmap", "setfacl"}
	r := fixUser(t, m, nil, true, false).run("", "fix", "--yes")
	if want := append(append([]string{}, installPodman...), grantMedia...); r.code != 0 || !slices.Equal(m.ran, want) {
		t.Errorf("homestead fix --yes = %v, ran %q; want exit 0, %q run", r, m.ran, want)
	}
	if strings.Contains(r.stdout, "[y/N]") {
		t.Errorf("homestead fix --yes asked: %q", r.stdout)
	}

	m = sharesHere()
	r = fixUser(t, m, nil, true, true).run("n\n", "fix")
	if r.code != 0 || len(m.ran) != 0 || !strings.HasSuffix(r.stdout, "Give Homestead write access to these? [y/N] Nothing was run.\n") {
		t.Errorf("homestead fix answered no = %v, ran %q; want exit 0, nothing run", r, m.ran)
	}
}

// The fix opens up only the folders it checks itself: one that is, or
// leads to, a system folder, one the rule of a share's folder refuses, and
// one on a filesystem with no ACLs are said, and left as they are; the
// grant of one reached through a link is of the folder it leads to. A path
// that breaks Save's rule is said by its error alone.
func TestFixShareFoldersChecksEachFolder(t *testing.T) {
	m := sharesHere()
	m.leadsTo = map[string]string{"/srv/lib": "/var/lib/media", "/srv/photos": "/data/photos"}
	m.refused = map[string]error{"/srv/state": &hostfolder.OwnFolderError{Dir: "/srv/state"}}
	m.noACLs = []string{"/mnt/card"}
	m.owners["/data/photos"] = [2]string{"photos", "photos"}
	m.folders = [][]*pb.LocalShareFolder{
		{
			{Path: "/etc/media", Problem: cantWrite},
			{Path: "/mnt/card", Problem: cantWrite},
			{Path: "/srv/\x1b]0;owned\x07", Problem: cantWrite},
			{Path: "/srv/lib", Problem: cantWrite},
			{Path: "/srv/photos", Problem: cantWrite},
			{Path: "/srv/state", Problem: cantWrite},
		},
		{{Path: "/srv/photos"}},
	}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	wantIn(t, "the output", r.stdout,
		"Share folders: a folder the daemon sent: the folder has a control character\n",
		"Share folders: /etc/media: a system folder; left as it is\n",
		"Share folders: /mnt/card: its filesystem has no ACLs; left as it is\n",
		"Share folders: /srv/lib: a system folder; left as it is\n",
		"Share folders: /srv/state: Homestead's own folder; left as it is\n",
		"Share folders: Homestead can't write /srv/photos\n  setfacl -R -P -m u:homestead:rwX /data/photos\n",
		"Share folders: /srv/photos: Homestead can write there now\n",
	)
	want := []string{
		"setfacl -R -P -m u:homestead:rwX /data/photos",
		"setfacl -R -P -d -m u:homestead:rwX,u:photos:rwX,g:photos:rwX /data/photos",
	}
	if r.code != 1 || !slices.Equal(m.ran, want) || strings.Contains(r.stdout, "owned") {
		t.Errorf("homestead fix = %v, ran %q; want exit 1 for the folders left, %q run, the bad path not shown", r, m.ran, want)
	}
}

// On a ZFS dataset with ACLs off, the fix turns them on first, and says it
// did. A folder still not writable afterwards is said, and the fix fails.
func TestFixShareFoldersOnZFS(t *testing.T) {
	m := sharesHere()
	m.owners["/tank/media/films"] = [2]string{"media", "media"}
	m.folders = [][]*pb.LocalShareFolder{
		{{Path: "/tank/media/films", Problem: cantWrite}},
		{{Path: "/tank/media/films", Problem: cantWrite}},
	}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	wantIn(t, "the output", r.stdout,
		"Share folders: Homestead can't write /tank/media/films\n  zfs set acltype=posixacl tank/media\n  setfacl -R -P -m u:homestead:rwX /tank/media/films\n",
		"Share folders: ACLs are on for tank/media now\n",
		"Share folders: /tank/media/films: Homestead still can't write there\n",
	)
	if r.code != 1 || len(m.ran) != 3 || m.ran[0] != "zfs set acltype=posixacl tank/media" {
		t.Errorf("homestead fix = %v, ran %q; want exit 1, ACLs turned on first", r, m.ran)
	}
}

// On a Mac, the fix has only share folders to fix: it gives the account
// the daemon runs as access through chmod, inherited by what is made
// there. A folder that needs Full Disk Access is said, with where to give
// it.
func TestFixShareFoldersOnAMac(t *testing.T) {
	m := &machine{account: "_homestead"}
	m.folders = [][]*pb.LocalShareFolder{
		{{Path: "/Users/media/Desktop/films", Problem: fullDiskAccess}, {Path: "/Volumes/Media", Problem: cantWrite}},
		{{Path: "/Users/media/Desktop/films", Problem: fullDiskAccess}, {Path: "/Volumes/Media"}},
	}
	u := fixUser(t, m, []uint32{80}, true, true)
	u.env.Linux = false
	r := u.run("y\n", "fix")
	want := "Share folders: /Users/media/Desktop/films: needs Full Disk Access: System Settings › Privacy & Security › Full Disk Access: add homestead\n" +
		"Share folders: Homestead can't write /Volumes/Media\n" +
		"  chmod -R +a '_homestead allow read,write,append,execute,delete,delete_child,readattr,writeattr,readextattr,writeextattr,readsecurity,file_inherit,directory_inherit' /Volumes/Media\n" +
		"Give Homestead write access to these? [y/N] output of chmod\n" +
		"Share folders: /Volumes/Media: Homestead can write there now\n"
	if r.code != 0 || r.stdout != want || len(m.ran) != 1 {
		t.Errorf("homestead fix = %v, ran %q; want exit 0 printing %q", r, m.ran, want)
	}
}
