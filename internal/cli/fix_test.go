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
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/hostfolder"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/rootfix"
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
	// turn, and foldersErr what they fail with, if anything; the share
	// folders the fix opens are shareFolders, by path, those it can't, and
	// how, refused, and the ZFS datasets' acltypes zfsACLs, by name;
	// account owns the daemon's socket: homestead, unless given. opened
	// counts the folders opened, by path.
	folders      [][]*pb.LocalShareFolder
	foldersErr   error
	shareFolders map[string]*fakeFolder
	refused      map[string]error
	zfsACLs      map[string]string
	account      string
	opened       map[string]int
	// record is root's record of the network folders given access, which the
	// fix reads and updates, and recordErr what reading it fails with;
	// wroteRecord says whether the fix updated it.
	record      []string
	recordErr   error
	wroteRecord bool
	fsys        fstest.MapFS // its root: files and links, as setUp makes it, and the files fix writes
	ran         []string     // the files written, as "write PATH", the commands run, as shown, and the grants, in order
	failing     string       // the command, as shown, that fails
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
	u.env.OpenShareFolder = func(path string, ownDirs []string) (ShareFolder, error) {
		if !slices.Equal(ownDirs, nodefiles.OwnDirs(u.env.DataDir)) {
			return nil, fmt.Errorf("checked with the own directories %q", ownDirs)
		}
		if err := m.refused[path]; err != nil {
			return nil, err
		}
		f, ok := m.shareFolders[path]
		if !ok {
			return nil, fmt.Errorf("no folder %s on the test's machine", path)
		}
		if m.opened == nil {
			m.opened = map[string]int{}
		}
		m.opened[path]++
		f.m, f.open = m, true
		return f, nil
	}
	u.env.Account = func(path string) (rootfix.Account, error) {
		if path != nodefiles.SocketPath(u.env.DataDir) {
			return rootfix.Account{}, fmt.Errorf("the account asked for by %s, not the socket", path)
		}
		return rootfix.Account{UID: 990, Name: cmp.Or(m.account, "homestead")}, nil
	}
	u.env.ReadRecord = func() ([]string, error) { return m.record, m.recordErr }
	u.env.UpdateRecord = func(add, drop []string) error {
		record := slices.Clone(m.record)
		for _, path := range add {
			if !slices.Contains(record, path) {
				record = append(record, path)
			}
		}
		m.record, m.wroteRecord = slices.DeleteFunc(record, func(path string) bool { return slices.Contains(drop, path) }), true
		return nil
	}
	u.env.Run = func(_ context.Context, args []string, out io.Writer) error {
		shown := strings.Join(args, " ")
		m.ran = append(m.ran, shown)
		if dataset, ok := strings.CutPrefix(shown, "zfs get -H -o value acltype "); ok {
			fmt.Fprintf(out, "%s\n", m.zfsACLs[dataset])
			return nil
		}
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
	u := userOn(t, stubDaemon(t, stubLocal{ports: ports, shares: m.shares, folders: m.folders, foldersCalls: new(atomic.Int32), foldersErr: m.foldersErr}))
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

// On a Mac with Podman, nothing that fix knows of can be wrong: it looks at
// no package, port or device, which only Linux has.
func TestFixOnAMacWithPodman(t *testing.T) {
	m := &machine{files: map[string]string{rootfix.MacPodmanPath: ""}} // no os-release
	u := fixUser(t, m, []uint32{80}, true, true)
	u.env.Linux = false
	r := u.run("y\n", "fix")
	if r.code != 0 || r.stdout != "Nothing to fix on this machine.\n" || len(m.ran) != 0 {
		t.Errorf("homestead fix = %v, ran %q; want exit 0, only that nothing is to fix", r, m.ran)
	}
}

// On a Mac with no Podman, fix installs it, with Podman's own installer,
// which runs the services container of a leader-eligible Mac.
func TestFixInstallsPodmanOnAMac(t *testing.T) {
	m := &machine{}
	u := fixUser(t, m, []uint32{80}, true, true)
	u.env.Linux = false
	r := u.run("y\n", "fix")
	var shown []string
	for _, command := range rootfix.MacPodmanCommands() {
		shown = append(shown, doctor.CommandLine(command))
	}
	want := "Podman: podman is not installed\n  " + strings.Join(shown, "\n  ") + "\nRun these? [y/N] "
	if r.code != 0 || !strings.HasPrefix(r.stdout, want) {
		t.Errorf("homestead fix = %v, want exit 0 starting %q", r, want)
	}
	var ran []string
	for _, command := range rootfix.MacPodmanCommands() {
		ran = append(ran, strings.Join(command, " "))
	}
	if !slices.Equal(m.ran, ran) {
		t.Errorf("ran %q, want %q in order", m.ran, ran)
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

// With no container that needs a port below 1024, the fix takes its own
// limit away: it sets the start back to 1024, removes its sysctl file, and
// has sysctl read that setting alone from its files again, which may set
// it otherwise. With no file of its, or a port still below 1024, it leaves
// the limit as it is.
func TestFixSetsThePortLimitBack(t *testing.T) {
	const portConf = "/etc/sysctl.d/60-homestead.conf"
	for _, ports := range [][]uint32{nil, {8088, 1024}} {
		m := everythingHere()
		m.files[portStart] = "80\n"
		m.files[portConf] = "net.ipv4.ip_unprivileged_port_start = 80\n"
		r := fixUser(t, m, ports, true, true).run("y\n", "fix")
		want := []string{"sysctl -w net.ipv4.ip_unprivileged_port_start=1024", "rm " + portConf, `sysctl --pattern ^-?net\.ipv4\.ip_unprivileged_port_start([[:space:]=]|$) --system`}
		if r.code != 0 || !slices.Equal(m.ran, want) {
			t.Errorf("ports %v: homestead fix = %v, ran %q; want exit 0, %q", ports, r, m.ran, want)
		}
		wantIn(t, "the output", r.stdout, "Low ports: no container needs a port below 1024 now; the limit goes back to the system's\n  sysctl -w net.ipv4.ip_unprivileged_port_start=1024\n  rm "+portConf+"\n")
	}

	m := everythingHere()
	m.files[portStart] = "80\n"
	m.files[portConf] = "net.ipv4.ip_unprivileged_port_start = 80\n"
	if r := fixUser(t, m, []uint32{80, 8088}, true, true).run("", "fix"); r.stdout != nothingToFix+"\n" {
		t.Errorf("with port 80 still published: homestead fix = %v, want nothing to fix", r)
	}
}

// A daemon that didn't list its containers' ports, as one with no list
// yet, leaves the limit an earlier fix lowered as it is: the ports the
// containers need aren't known.
func TestFixKeepsThePortLimitWhenThePortsArentKnown(t *testing.T) {
	const portConf = "/etc/sysctl.d/60-homestead.conf"
	m := everythingHere()
	m.files[portStart] = "80\n"
	m.files[portConf] = "net.ipv4.ip_unprivileged_port_start = 80\n"
	u := userOn(t, stubDaemon(t, stubLocal{portsErr: connect.NewError(connect.CodeUnavailable, "no list of containers yet")}))
	m.setUp(u, true, true)
	r := u.run("y\n", "fix")
	want := "This machine's daemon didn't list its containers' ports (unavailable), so they aren't checked.\n" + nothingToFix + "\n"
	if r.code != 0 || r.stdout != want || len(m.ran) != 0 {
		t.Errorf("homestead fix = %v, ran %q; want exit 0 printing %q, nothing run", r, m.ran, want)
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

// With no daemon to answer, the fix runs what it finds without it, says
// what it couldn't look at, and fails for the network folders it couldn't
// fix.
func TestFixGoesOnWhenTheDaemonDoesNotAnswer(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian13}, programs: []string{"newuidmap"}}
	u := userOn(t, shortDir(t)) // no daemon
	m.setUp(u, true, true)
	r := u.run("y\n", "fix")
	wantIn(t, "the output", r.stdout,
		"This machine's daemon didn't list its containers' ports (\"unavailable: dial unix ", "\"), so they aren't checked.\n",
		"This machine's daemon didn't list its devices (\"unavailable: dial unix ", "\"), so none are fixed.\n",
		"apt-get install -y podman",
		"This machine's daemon didn't list its network folders (\"unavailable: dial unix ", "\"), so none are fixed.\n")
	if r.code != 1 || strings.Join(m.ran, "|") != strings.Join(installPodman, "|") {
		t.Errorf("homestead fix = %v, ran %q; want the package fix run, and exit 1", r, m.ran)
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

// fakeFolder is a network folder on the test's machine, as the fix opens
// it: where it leads, its mount's ID, whether its filesystem keeps ACLs,
// what its grant leaves out, whether its grant is cut short, and what its
// revoke leaves out.
type fakeFolder struct {
	path       string
	mount      uint64
	noACLs     bool
	left       rootfix.Left
	cutShort   bool
	granting   func() // runs as the grant starts, if set
	revokeLeft rootfix.Left

	m    *machine
	open bool
}

func (f *fakeFolder) Path() string    { return f.path }
func (f *fakeFolder) MountID() uint64 { return f.mount }

func (f *fakeFolder) KeepsACLs() (bool, error) { return !f.noACLs, nil }

func (f *fakeFolder) Describe(a rootfix.Account) ([]string, error) {
	return []string{"ACL entries for " + a.Name + " on " + f.path}, nil
}

func (f *fakeFolder) Grant(a rootfix.Account) rootfix.Left {
	if !f.open {
		f.m.ran = append(f.m.ran, "grant through a closed folder")
	}
	f.m.ran = append(f.m.ran, "grant "+f.path+" for "+a.Name)
	if f.granting != nil {
		f.granting()
	}
	if f.cutShort {
		panic(errGrantCutShort)
	}
	return f.left
}

// errGrantCutShort is what a grant that is cut short panics with: the run
// ends there, as at the helper's time limit, or on Ctrl-C.
var errGrantCutShort = errors.New("the grant was cut short")

// Within reports whether the folder is one of wanted, or inside one, by
// its path.
func (f *fakeFolder) Within(wanted []string) (bool, error) {
	return slices.ContainsFunc(wanted, func(w string) bool { return f.path == w || strings.HasPrefix(f.path, w+"/") }), nil
}

func (f *fakeFolder) DescribeRevoke(a rootfix.Account) []string {
	return []string{"ACL entries for " + a.Name + " off " + f.path}
}

// Revoke returns what the test set it to leave, and the folders of wanted
// inside the folder, by their paths.
func (f *fakeFolder) Revoke(a rootfix.Account, wanted []string) (rootfix.Left, []string) {
	if !f.open {
		f.m.ran = append(f.m.ran, "revoke through a closed folder")
	}
	f.m.ran = append(f.m.ran, "revoke "+f.path+" for "+a.Name+", keeping "+strings.Join(wanted, " "))
	var kept []string
	for _, w := range wanted {
		if strings.HasPrefix(w, f.path+"/") {
			kept = append(kept, w)
		}
	}
	return f.revokeLeft, kept
}

func (f *fakeFolder) Close() error {
	if !f.open {
		return errors.New("closed twice")
	}
	f.open = false
	return nil
}

// wantClosed fails the test unless every folder the fix opened is closed.
func wantClosed(t *testing.T, m *machine) {
	t.Helper()
	for path, f := range m.shareFolders {
		if f.open {
			t.Errorf("the folder %s is still open", path)
		}
	}
}

// mountinfo is /proc/self/mountinfo of a machine with a disk at /, mount
// 22, and ZFS datasets at /vault/media, 31, with ACLs off, and /vault/films,
// 32, with NFSv4 ACLs.
const mountinfo = `22 1 179:2 / / rw,noatime shared:1 - ext4 /dev/mmcblk0p2 rw
31 22 0:41 / /vault/media rw,relatime shared:13 - zfs vault/media rw,xattr,noacl
32 22 0:42 / /vault/films rw,relatime shared:14 - zfs vault/films rw,xattr,nfs4acl
`

// sharesHere is a Linux machine with all Homestead needs, whose daemon
// lists its writable network folders: films, which Homestead can
// write in, and media, which it can't, both on the disk at /.
func sharesHere() *machine {
	m := everythingHere()
	m.files[mountinfoPath] = mountinfo
	m.shareFolders = map[string]*fakeFolder{"/srv/media": {path: "/srv/media", mount: 22}}
	m.folders = [][]*pb.LocalShareFolder{
		{{Path: "/srv/films"}, {Path: "/srv/media", Problem: cantWrite}},
		{{Path: "/srv/films"}, {Path: "/srv/media"}},
	}
	return m
}

// The fix gives the homestead account write access to the network folder it
// can't write in: it opens the folder and checks it, shows what the grant
// does, asks, grants through the folder it opened, and has the daemon
// check the folder again, which it says. The folder Homestead can write in
// is left alone.
func TestFixShareFolders(t *testing.T) {
	m := sharesHere()
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	want := "Network folders: Homestead can't write /srv/media\n" +
		"  ACL entries for homestead on /srv/media\n" +
		"Give Homestead write access to these? [y/N] " +
		"Network folders: /srv/media: Homestead can write there now\n"
	if r.code != 0 || r.stdout != want {
		t.Errorf("homestead fix = %v, want exit 0 printing %q", r, want)
	}
	if want := []string{"grant /srv/media for homestead"}; !slices.Equal(m.ran, want) || m.opened["/srv/media"] != 1 {
		t.Errorf("ran %q, opened %v; want %q, the folder opened once", m.ran, m.opened, want)
	}
	if want := []string{"/srv/media"}; !m.wroteRecord || !slices.Equal(m.record, want) {
		t.Errorf("recorded %q (written: %v), want %q", m.record, m.wroteRecord, want)
	}
	wantClosed(t, m)
}

// noLongerHere is a Linux machine with all Homestead needs, whose record
// holds /srv/old, which its daemon lists no writable network folder at:
// the share was deleted, made read-only, or moved. Its folders are
// /srv/films and /srv/media, which Homestead can write in.
func noLongerHere() *machine {
	m := everythingHere()
	m.files[mountinfoPath] = mountinfo
	m.record = []string{"/srv/media", "/srv/old"}
	m.shareFolders = map[string]*fakeFolder{"/srv/old": {path: "/srv/old", mount: 22}}
	m.folders = [][]*pb.LocalShareFolder{{{Path: "/srv/films"}, {Path: "/srv/media"}}}
	return m
}

// A recorded folder that no writable network folder has any more loses the
// account's access: the fix opens it and checks it, shows the revoke
// before it asks, revokes through the folder it opened, keeping the
// folders still wanted, and records the folders it gave access to that
// are still wanted.
func TestFixShareFoldersRevokes(t *testing.T) {
	m := noLongerHere()
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	want := "Network folders: Homestead no longer needs /srv/old\n" +
		"  ACL entries for homestead off /srv/old\n" +
		"Take Homestead's access off these? [y/N] " +
		"Network folders: /srv/old: access taken back\n"
	if r.code != 0 || r.stdout != want {
		t.Errorf("homestead fix = %v, want exit 0 printing %q", r, want)
	}
	if want := []string{"revoke /srv/old for homestead, keeping /srv/films /srv/media"}; !slices.Equal(m.ran, want) {
		t.Errorf("ran %q, want %q", m.ran, want)
	}
	if want := []string{"/srv/media"}; !m.wroteRecord || !slices.Equal(m.record, want) {
		t.Errorf("recorded %q (written: %v), want %q", m.record, m.wroteRecord, want)
	}
	wantClosed(t, m)

	m = noLongerHere()
	r = fixUser(t, m, nil, true, true).run("n\n", "fix")
	if r.code != 0 || len(m.ran) != 0 || m.wroteRecord {
		t.Errorf("answered no: homestead fix = %v, ran %q, wrote the record %v; want nothing run or recorded", r, m.ran, m.wroteRecord)
	}
	wantClosed(t, m)
}

// A grant and a revoke in one run are shown together, under one question,
// and the grant runs first.
func TestFixShareFoldersGrantsAndRevokes(t *testing.T) {
	m := noLongerHere()
	m.shareFolders["/srv/media"] = &fakeFolder{path: "/srv/media", mount: 22}
	m.folders = [][]*pb.LocalShareFolder{
		{{Path: "/srv/films"}, {Path: "/srv/media", Problem: cantWrite}},
		{{Path: "/srv/films"}, {Path: "/srv/media"}},
	}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	wantIn(t, "the output", r.stdout,
		"Network folders: Homestead can't write /srv/media\n  ACL entries for homestead on /srv/media\n"+
			"Network folders: Homestead no longer needs /srv/old\n  ACL entries for homestead off /srv/old\n"+
			"Change Homestead's access to these? [y/N] ",
		"Network folders: /srv/media: Homestead can write there now\n",
	)
	if want := []string{"grant /srv/media for homestead", "revoke /srv/old for homestead, keeping /srv/films /srv/media"}; r.code != 0 || !slices.Equal(m.ran, want) {
		t.Errorf("homestead fix = %v, ran %q; want exit 0, %q", r, m.ran, want)
	}
	wantClosed(t, m)
}

// Revoking a folder that holds one still wanted keeps that one's access,
// which the revoke is given; a folder inside one still wanted has nothing
// taken back. A recorded folder that is gone is dropped from the record,
// with nothing said; the one revoked is dropped, and the folder it kept,
// and the one inside a folder still wanted, are recorded.
func TestFixShareFoldersRevokesAroundWantedFolders(t *testing.T) {
	m := everythingHere()
	m.files[mountinfoPath] = mountinfo
	m.record = []string{"/srv/media", "/srv/media/movies/old", "/srv/gone"}
	m.refused = map[string]error{"/srv/gone": fmt.Errorf("lstat /srv/gone: %w", fs.ErrNotExist)}
	m.shareFolders = map[string]*fakeFolder{
		"/srv/media":            {path: "/srv/media", mount: 22},
		"/srv/media/movies/old": {path: "/srv/media/movies/old", mount: 22},
	}
	m.folders = [][]*pb.LocalShareFolder{{{Path: "/srv/media/movies"}}}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	if want := []string{"revoke /srv/media for homestead, keeping /srv/media/movies"}; r.code != 0 || !slices.Equal(m.ran, want) {
		t.Errorf("homestead fix = %v, ran %q; want exit 0, %q", r, m.ran, want)
	}
	if strings.Contains(r.stdout, "/srv/media/movies/old") || strings.Contains(r.stdout, "/srv/gone") {
		t.Errorf("homestead fix said %q; want nothing of the folder inside one wanted, or the one gone", r.stdout)
	}
	if want := []string{"/srv/media/movies/old", "/srv/media/movies"}; !m.wroteRecord || !slices.Equal(m.record, want) {
		t.Errorf("recorded %q (written: %v), want %q", m.record, m.wroteRecord, want)
	}
	wantClosed(t, m)
}

// A recorded folder the fix refuses to open, or whose revoke fails on
// anything, is said, and fails the fix, and stays in the record, for the
// next run to try again.
func TestFixShareFoldersSaysWhatTheRevokeLeft(t *testing.T) {
	m := noLongerHere()
	m.record = append(m.record, "/srv/lib")
	m.refused = map[string]error{"/srv/lib": &hostfolder.SystemFolderError{Dir: "/var"}}
	m.shareFolders["/srv/old"].revokeLeft = rootfix.Left{Failed: 1, Failure: errors.New(`"/srv/old/a": operation not permitted`)}
	r := fixUser(t, m, nil, true, false).run("", "fix", "--yes")
	wantIn(t, "the output", r.stdout,
		"Network folders: /srv/lib: a system folder; its access is left as it is\n",
		"Network folders: /srv/old: 1 failed, the first \"/srv/old/a\": operation not permitted\n",
	)
	if r.code != 1 || strings.Contains(r.stdout, "access taken back") {
		t.Errorf("homestead fix = %v, want exit 1, no access said taken back", r)
	}
	if want := []string{"/srv/media", "/srv/old", "/srv/lib"}; !slices.Equal(m.record, want) {
		t.Errorf("recorded %q, want %q: the record as it was, with those to try again", m.record, want)
	}
	wantClosed(t, m)
}

// A record the fix can't trust stops the network folders' fix: nothing is
// granted or revoked, and the error says why.
func TestFixShareFoldersStopsAtABadRecord(t *testing.T) {
	m := noLongerHere()
	m.recordErr = errors.New("the record's /var/lib/homestead-fix belongs to user 990, not root")
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	if r.code != 1 || len(m.ran) != 0 || m.wroteRecord || !strings.Contains(r.stderr, "belongs to user 990, not root") {
		t.Errorf("homestead fix = %v, ran %q, wrote the record %v; want exit 1 naming the record, nothing run", r, m.ran, m.wroteRecord)
	}
}

// --yes gives the access without asking, with no terminal to ask on; the
// other fixes run at once too. Without it, an answer that isn't yes grants
// nothing.
func TestFixShareFoldersYes(t *testing.T) {
	m := sharesHere()
	m.programs = []string{"newuidmap"}
	r := fixUser(t, m, nil, true, false).run("", "fix", "--yes")
	if want := append(slices.Clone(installPodman), "grant /srv/media for homestead"); r.code != 0 || !slices.Equal(m.ran, want) {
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
	wantClosed(t, m)
}

// The fix opens up only the folders it opens and checks itself: one that
// is, holds or leads to a system folder, one the rule of a network folder
// refuses, one that changed as it was checked, one that leads to a path
// that breaks Save's rule, and one on a filesystem with no ACLs are said,
// and left as they are. A path from the daemon that breaks Save's rule is
// said by its error alone.
func TestFixShareFoldersChecksEachFolder(t *testing.T) {
	m := sharesHere()
	m.refused = map[string]error{
		"/srv/lib":   &hostfolder.SystemFolderError{Dir: "/var"},
		"/srv/state": &hostfolder.OwnFolderError{Dir: "/srv/state"},
		"/srv/gone":  fmt.Errorf("lstat /srv/gone: %w", fs.ErrNotExist),
		"/srv/swap":  fmt.Errorf("%w: /srv/swap is a symbolic link", hostfolder.ErrChanged),
	}
	m.shareFolders = map[string]*fakeFolder{
		"/srv/link":   {path: "/srv/\x1b]0;owned\x07", mount: 22},
		"/mnt/card":   {path: "/mnt/card", mount: 22, noACLs: true},
		"/srv/photos": {path: "/data/photos", mount: 22},
	}
	m.folders = [][]*pb.LocalShareFolder{
		{
			{Path: "/mnt/card", Problem: cantWrite},
			{Path: "/srv/\x1b]0;owned\x07", Problem: cantWrite},
			{Path: "/srv/gone", Problem: cantWrite},
			{Path: "/srv/lib", Problem: cantWrite},
			{Path: "/srv/link", Problem: cantWrite},
			{Path: "/srv/photos", Problem: cantWrite},
			{Path: "/srv/state", Problem: cantWrite},
			{Path: "/srv/swap", Problem: cantWrite},
		},
		{{Path: "/srv/photos"}},
	}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	wantIn(t, "the output", r.stdout,
		"Network folders: a folder the daemon sent: the folder has a control character\n",
		"Network folders: /mnt/card: its filesystem has no ACLs; left as it is\n",
		"Network folders: /srv/gone: no such folder; left as it is\n",
		"Network folders: /srv/lib: a system folder; left as it is\n",
		"Network folders: /srv/link: leads to a path that breaks the rule: the folder has a control character; left as it is\n",
		"Network folders: /srv/state: Homestead's own folder; left as it is\n",
		"Network folders: /srv/swap: changed as it was checked; left as it is\n",
		"Network folders: Homestead can't write /srv/photos\n  ACL entries for homestead on /data/photos\n",
		"Network folders: /srv/photos: Homestead can write there now\n",
	)
	if want := []string{"grant /data/photos for homestead"}; r.code != 1 || !slices.Equal(m.ran, want) || strings.Contains(r.stdout, "owned") {
		t.Errorf("homestead fix = %v, ran %q; want exit 1 for the folders left, %q run, the bad path not shown", r, m.ran, want)
	}
	wantClosed(t, m)
}

// On a ZFS dataset with ACLs off, the fix turns them on first, once for
// all its folders, and says it did; it asks zfs, before it asks the user.
// A dataset with ACLs of another kind is left as it is. A folder still
// not writable afterwards is said, and the fix fails.
func TestFixShareFoldersOnZFS(t *testing.T) {
	m := sharesHere()
	m.zfsACLs = map[string]string{"vault/media": "off", "vault/films": "nfsv4"}
	m.shareFolders = map[string]*fakeFolder{
		"/vault/media/films": {path: "/vault/media/films", mount: 31, noACLs: true},
		"/vault/media/shows": {path: "/vault/media/shows", mount: 31, noACLs: true},
		"/vault/films":       {path: "/vault/films", mount: 32},
	}
	m.folders = [][]*pb.LocalShareFolder{
		{{Path: "/vault/films", Problem: cantWrite}, {Path: "/vault/media/films", Problem: cantWrite}, {Path: "/vault/media/shows", Problem: cantWrite}},
		{{Path: "/vault/films", Problem: cantWrite}, {Path: "/vault/media/films", Problem: cantWrite}, {Path: "/vault/media/shows"}},
	}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	wantIn(t, "the output", r.stdout,
		"Network folders: /vault/films: its ZFS dataset's ACLs are \"nfsv4\"; left as it is\n",
		"Network folders: Homestead can't write /vault/media/films\n  zfs set acltype=posixacl vault/media\n  ACL entries for homestead on /vault/media/films\n",
		"Network folders: Homestead can't write /vault/media/shows\n  ACL entries for homestead on /vault/media/shows\n",
		"Network folders: ACLs are on for vault/media now\n",
		"Network folders: /vault/media/films: Homestead still can't write there\n",
		"Network folders: /vault/media/shows: Homestead can write there now\n",
	)
	want := []string{
		"zfs get -H -o value acltype vault/films",
		"zfs get -H -o value acltype vault/media",
		"zfs get -H -o value acltype vault/media",
		"zfs set acltype=posixacl vault/media",
		"grant /vault/media/films for homestead",
		"grant /vault/media/shows for homestead",
	}
	if r.code != 1 || !slices.Equal(m.ran, want) {
		t.Errorf("homestead fix = %v, ran %q; want exit 1, %q", r, m.ran, want)
	}
	wantClosed(t, m)
}

// What a grant left out is said, by kind; a grant that failed on anything
// fails the fix.
func TestFixShareFoldersSaysWhatTheGrantLeft(t *testing.T) {
	m := sharesHere()
	m.shareFolders["/srv/media"].left = rootfix.Left{Links: 2, Failed: 1, Failure: errors.New(`"/srv/media/a": operation not permitted`)}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	wantIn(t, "the output", r.stdout, "Network folders: /srv/media: left as they are: 2 symbolic links; 1 failed, the first \"/srv/media/a\": operation not permitted\n")
	if r.code != 1 {
		t.Errorf("homestead fix = %v, want exit 1", r)
	}
}

// The record holds the folders the fix gave access to: those it granted
// before, and each it ran a grant on now, though the grant failed on
// something in it; never a folder Homestead could write in already, nor
// one whose grant was refused, whose access a revoke would take though
// the fix never gave it.
func TestFixShareFoldersRecordsWhatItGranted(t *testing.T) {
	m := sharesHere()
	m.record = []string{"/srv/films"}
	m.refused = map[string]error{"/srv/lib": &hostfolder.SystemFolderError{Dir: "/var"}}
	m.shareFolders["/srv/media"].left = rootfix.Left{Failed: 1, Failure: errors.New(`"/srv/media/a": operation not permitted`)}
	m.shareFolders["/srv/new"] = &fakeFolder{path: "/srv/new", mount: 22}
	m.folders = [][]*pb.LocalShareFolder{
		{{Path: "/srv/films"}, {Path: "/srv/lib", Problem: cantWrite}, {Path: "/srv/media", Problem: cantWrite}, {Path: "/srv/new", Problem: cantWrite}, {Path: "/srv/open"}},
		{{Path: "/srv/films"}, {Path: "/srv/lib", Problem: cantWrite}, {Path: "/srv/media", Problem: cantWrite}, {Path: "/srv/new"}, {Path: "/srv/open"}},
	}
	r := fixUser(t, m, nil, true, false).run("", "fix", "--yes")
	if want := []string{"/srv/films", "/srv/media", "/srv/new"}; r.code != 1 || !m.wroteRecord || !slices.Equal(m.record, want) {
		t.Errorf("homestead fix = %v, recorded %q (written: %v); want exit 1, %q", r, m.record, m.wroteRecord, want)
	}
	wantClosed(t, m)
}

// A run cut short in a grant, as at the helper's time limit or on Ctrl-C,
// has recorded the folders it was to grant before the first grant ran:
// what that grant gave stays known, for a revoke to take it back.
func TestFixShareFoldersRecordsAGrantBeforeItRuns(t *testing.T) {
	m := sharesHere()
	m.record = []string{"/srv/old"}
	m.shareFolders["/srv/old"] = &fakeFolder{path: "/srv/old", mount: 22}
	m.shareFolders["/srv/media"].cutShort = true
	u := fixUser(t, m, nil, true, false)
	func() {
		defer func() {
			if p := recover(); p != errGrantCutShort {
				t.Fatalf("the run ended with %v, want the grant cut short", p)
			}
		}()
		u.run("", "fix", "--yes")
	}()
	if want := []string{"/srv/old", "/srv/media"}; !m.wroteRecord || !slices.Equal(m.record, want) {
		t.Errorf("recorded %q (written: %v), want %q: the record as it was, and the folder to grant", m.record, m.wroteRecord, want)
	}
}

// A grant that fails on one file in a folder gave access to all else in
// it: the folder is recorded, for a revoke to take it back.
func TestFixShareFoldersRecordsAGrantThatFailedOnAFile(t *testing.T) {
	m := sharesHere()
	m.shareFolders["/srv/media"].left = rootfix.Left{Failed: 1, Failure: errors.New(`"/srv/media/a": operation not permitted`)}
	r := fixUser(t, m, nil, true, false).run("", "fix", "--yes")
	if want := []string{"/srv/media"}; r.code != 1 || !m.wroteRecord || !slices.Equal(m.record, want) {
		t.Errorf("homestead fix = %v, recorded %q (written: %v); want exit 1, %q", r, m.record, m.wroteRecord, want)
	}
}

// A recorded folder inside one still wanted has nothing taken back, and
// stays recorded: once that one goes, its access is taken back.
func TestFixShareFoldersKeepsRecordingAFolderInsideAWantedOne(t *testing.T) {
	m := everythingHere()
	m.files[mountinfoPath] = mountinfo
	m.record = []string{"/srv/media/movies/old"}
	m.shareFolders = map[string]*fakeFolder{"/srv/media/movies/old": {path: "/srv/media/movies/old", mount: 22}}
	m.folders = [][]*pb.LocalShareFolder{{{Path: "/srv/media/movies"}}}
	r := fixUser(t, m, nil, true, false).run("", "fix", "--yes")
	if want := []string{"/srv/media/movies/old"}; r.code != 0 || len(m.ran) != 0 || !slices.Equal(m.record, want) {
		t.Errorf("homestead fix = %v, ran %q, recorded %q; want exit 0, nothing run, the record kept as %q", r, m.ran, m.record, want)
	}
	wantClosed(t, m)
}

// A folder still wanted that a revoke keeps, inside the folder revoked,
// keeps the access the fix gave that folder: it is recorded, for a revoke
// to take it back once it goes.
func TestFixShareFoldersRecordsTheFoldersARevokeKept(t *testing.T) {
	m := everythingHere()
	m.files[mountinfoPath] = mountinfo
	m.record = []string{"/srv/media"}
	m.shareFolders = map[string]*fakeFolder{"/srv/media": {path: "/srv/media", mount: 22}}
	m.folders = [][]*pb.LocalShareFolder{{{Path: "/srv/films"}, {Path: "/srv/media/movies"}}}
	r := fixUser(t, m, nil, true, false).run("", "fix", "--yes")
	if want := []string{"/srv/media/movies"}; r.code != 0 || !m.wroteRecord || !slices.Equal(m.record, want) {
		t.Errorf("homestead fix = %v, recorded %q (written: %v); want exit 0, %q", r, m.record, m.wroteRecord, want)
	}
	wantClosed(t, m)
}

// Two runs at once, the daemon's and one by hand, keep each other's
// record: each write of the record changes the record as it is then by
// what its own run did. The daemon's run may go while a person is asked,
// and a person's while the daemon's grants. The run by hand grants
// /srv/media, and the daemon's /srv/films; the daemon lists both.
func TestFixShareFoldersRunsAtOnceKeepEachOthersRecord(t *testing.T) {
	setUp := func() (byHand, daemons *user, films *fakeFolder, record func() []string) {
		person, daemon := everythingHere(), everythingHere()
		person.files[mountinfoPath], daemon.files[mountinfoPath] = mountinfo, mountinfo
		person.shareFolders = map[string]*fakeFolder{"/srv/media": {path: "/srv/media", mount: 22}}
		person.folders = [][]*pb.LocalShareFolder{
			{{Path: "/srv/films"}, {Path: "/srv/media", Problem: cantWrite}},
			{{Path: "/srv/films"}, {Path: "/srv/media"}},
		}
		films = &fakeFolder{path: "/srv/films", mount: 22}
		daemon.shareFolders = map[string]*fakeFolder{"/srv/films": films}
		daemon.folders = [][]*pb.LocalShareFolder{
			{{Path: "/srv/films", Problem: cantWrite}, {Path: "/srv/media"}},
			{{Path: "/srv/films"}, {Path: "/srv/media"}},
		}
		byHand, daemons = fixUser(t, person, nil, true, true), fixUser(t, daemon, nil, true, false)
		daemons.env.ReadRecord, daemons.env.UpdateRecord = byHand.env.ReadRecord, byHand.env.UpdateRecord // one machine's record
		return byHand, daemons, films, func() []string { return slices.Sorted(slices.Values(person.record)) }
	}
	want := []string{"/srv/films", "/srv/media"}

	byHand, daemons, _, record := setUp()
	var inner result
	asked := &readHook{r: strings.NewReader("y\n"), first: func() { inner = daemons.run("", "fix", "--yes") }}
	if r := byHand.runFrom(asked, "fix"); r.code != 0 || inner.code != 0 || !slices.Equal(record(), want) {
		t.Errorf("the daemon's run while a person is asked: by hand %v, the daemon's %v, recorded %q; want both exit 0, %q", r, inner, record(), want)
	}

	byHand, daemons, films, record := setUp()
	films.granting = func() { inner = byHand.run("y\n", "fix") }
	if r := daemons.run("", "fix", "--yes"); r.code != 0 || inner.code != 0 || !slices.Equal(record(), want) {
		t.Errorf("a run by hand while the daemon's grants: the daemon's %v, by hand %v, recorded %q; want both exit 0, %q", r, inner, record(), want)
	}
}

// readHook is standard input that runs first as the run first reads it:
// as it asks.
type readHook struct {
	r     io.Reader
	first func()
}

func (h *readHook) Read(p []byte) (int, error) {
	if h.first != nil {
		first := h.first
		h.first = nil
		first()
	}
	return h.r.Read(p)
}

// A daemon that doesn't list its network folders fixes none, which the fix
// says, and fails.
func TestFixShareFoldersWithoutTheDaemonsList(t *testing.T) {
	m := everythingHere()
	m.foldersErr = connect.NewError(connect.CodeUnavailable, "no list of shares yet")
	r := fixUser(t, m, nil, true, true).run("", "fix")
	wantIn(t, "the output", r.stdout, "This machine's daemon didn't list its network folders (")
	if r.code != 1 || len(m.ran) != 0 {
		t.Errorf("homestead fix = %v, ran %q; want exit 1, nothing run", r, m.ran)
	}
}

// On a Mac, the fix has only network folders to fix, and reads no mounts: it
// gives the account the daemon runs as access through the folder it
// opened. A folder that needs Full Disk Access is said, with where to give
// it.
func TestFixShareFoldersOnAMac(t *testing.T) {
	m := &machine{account: "_homestead", shareFolders: map[string]*fakeFolder{"/Volumes/Media": {path: "/Volumes/Media"}}, files: map[string]string{rootfix.MacPodmanPath: ""}}
	m.folders = [][]*pb.LocalShareFolder{
		{{Path: "/Users/media/Desktop/films", Problem: fullDiskAccess}, {Path: "/Volumes/Media", Problem: cantWrite}},
		{{Path: "/Users/media/Desktop/films", Problem: fullDiskAccess}, {Path: "/Volumes/Media"}},
	}
	u := fixUser(t, m, []uint32{80}, true, true)
	u.env.Linux = false
	r := u.run("y\n", "fix")
	want := "Network folders: /Users/media/Desktop/films: needs Full Disk Access: System Settings › Privacy & Security › Full Disk Access: add homestead\n" +
		"Network folders: Homestead can't write /Volumes/Media\n" +
		"  ACL entries for _homestead on /Volumes/Media\n" +
		"Give Homestead write access to these? [y/N] " +
		"Network folders: /Volumes/Media: Homestead can write there now\n"
	if r.code != 0 || r.stdout != want || !slices.Equal(m.ran, []string{"grant /Volumes/Media for _homestead"}) {
		t.Errorf("homestead fix = %v, ran %q; want exit 0 printing %q", r, m.ran, want)
	}
	wantClosed(t, m)
}

// The error of a fix that fails says what failed, each thing on a line of
// its own, for homestead-fix to print last; the fix has printed it
// already, so homestead fix doesn't print it again (ErrReported). A folder
// granted in the same run leaves its refused neighbour's reason the error.
func TestFixErrorSaysWhatFailed(t *testing.T) {
	refusedAndGranted := sharesHere()
	refusedAndGranted.refused = map[string]error{"/srv/lib": &hostfolder.SystemFolderError{Dir: "/var"}}
	refusedAndGranted.folders = [][]*pb.LocalShareFolder{
		{{Path: "/srv/lib", Problem: cantWrite}, {Path: "/srv/media", Problem: cantWrite}},
		{{Path: "/srv/lib", Problem: cantWrite}, {Path: "/srv/media"}},
	}
	grantFailed := sharesHere()
	grantFailed.shareFolders["/srv/media"].left = rootfix.Left{Failed: 1, Failure: errors.New(`"/srv/media/a": operation not permitted`)}
	stillCantWrite := sharesHere()
	stillCantWrite.folders[1] = []*pb.LocalShareFolder{{Path: "/srv/media", Problem: cantWrite}}
	noList := everythingHere()
	noList.foldersErr = connect.NewError(connect.CodeUnavailable, "no list of shares yet")
	for _, tc := range []struct {
		name string
		m    *machine
		want string
	}{
		{"a fix by hand", &machine{files: map[string]string{osRelease: debian12}, programs: []string{"newuidmap"}}, "Podman: no command for this system: install it yourself"},
		{"a refused folder", refusedAndGranted, "Network folders: /srv/lib: a system folder"},
		{"a grant that failed", grantFailed, `Network folders: /srv/media: 1 failed, the first "/srv/media/a": operation not permitted`},
		{"a folder still not writable", stillCantWrite, "Network folders: /srv/media: Homestead still can't write there"},
		{"no list of folders", noList, "the daemon didn't list its network folders (unavailable)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := fixUser(t, tc.m, nil, true, false)
			err := Command([]string{"fix", "--yes"}, strings.NewReader(""), io.Discard, u.env)
			if err == nil || err.Error() != tc.want || !errors.Is(err, ErrReported) {
				t.Errorf("homestead fix --yes = %v, want %q, marked ErrReported", err, tc.want)
			}
		})
	}
}
