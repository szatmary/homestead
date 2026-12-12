package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"strconv"
	"strings"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/rootfix"
)

// The files and programs that fix looks at on the machine, past the devices.
const (
	osReleasePath = "/etc/os-release"
	portStartPath = "/proc/sys/net/ipv4/ip_unprivileged_port_start"
	setfaclPath   = "/usr/bin/setfacl" // the program the udev rules run
)

const nothingToFix = "Nothing to fix on this machine."

// fix is `homestead fix`: it works out what root can set right on this
// machine, from what is missing, what its containers publish, and the devices
// they use, shows the files and commands, and writes and runs them once the
// user agrees. It writes and runs only what rootfix builds: the daemon tells
// it port numbers and shares, which it checks, and nothing else. A machine
// that is not Linux has nothing for it to fix.
func (c *invocation) fix(args []string) error {
	d, _, err := c.localDaemon("fix", args, NoOperand, noFlags)
	if err != nil {
		return err
	}
	defer d.close()
	if !c.env.Linux {
		fmt.Fprintln(c.out, nothingToFix)
		return nil
	}
	if !c.env.Root {
		return errors.New("homestead fix needs root: run " + doctor.FixCommand)
	}
	var ports []uint32
	resp, err := d.local.Ports(context.Background(), &pb.LocalServicePortsRequest{})
	if err == nil {
		ports = resp.GetPorts()
	} else {
		fmt.Fprintf(c.out, "This machine's daemon didn't list its containers' ports (%s), so they aren't checked.\n", daemonError(err))
	}
	fixes, err := c.fixes(ports)
	if err != nil {
		return err
	}
	shares, err := d.local.Devices(context.Background(), &pb.LocalServiceDevicesRequest{})
	if err == nil {
		more, err := c.deviceFixes(shares.GetShares())
		if err != nil {
			return err
		}
		fixes = append(fixes, more...)
	} else {
		fmt.Fprintf(c.out, "This machine's daemon didn't list its devices (%s), so none are fixed.\n", daemonError(err))
	}
	if len(fixes) == 0 {
		fmt.Fprintln(c.out, nothingToFix)
		return nil
	}
	runnable, byHand := false, false
	for _, f := range fixes {
		fmt.Fprintf(c.out, "%s: %s\n", f.Check, f.Found)
		if f.ByHand != "" {
			fmt.Fprintf(c.out, "  %s\n", f.ByHand)
			byHand = true
		}
		for _, file := range f.Files {
			fmt.Fprintf(c.out, "  write %s\n", file.Path)
			runnable = true
		}
		for _, command := range f.Commands {
			fmt.Fprintf(c.out, "  %s\n", doctor.CommandLine(command))
			runnable = true
		}
	}
	switch {
	case !runnable && byHand:
		return ErrReported
	case !runnable: // what was found is all there is to say
		return nil
	case !c.env.IsTerminal:
		fmt.Fprintln(c.out, "No terminal to confirm on, so nothing was run.")
		return ErrReported
	}
	fmt.Fprint(c.out, "Run these? [y/N] ")
	reply, err := c.readLine("the answer to whether to run the commands")
	if err != nil {
		return err
	}
	if reply = strings.ToLower(reply); reply != "y" && reply != "yes" {
		fmt.Fprintln(c.out, "Nothing was run.")
		return nil
	}
	for _, f := range fixes {
		for _, file := range f.Files {
			if err := c.env.WriteFile(file.Path, file.Text, file.Mode); err != nil {
				return fmt.Errorf("write %s: %w", file.Path, err)
			}
		}
		for _, command := range f.Commands {
			if err := c.env.Run(context.Background(), command, c.out); err != nil {
				return fmt.Errorf("%s failed: %w", doctor.CommandLine(command), err)
			}
		}
	}
	return nil
}

// daemonError is err, from a call to the daemon, as fix shows it: of the
// daemon's answer, only its code, as its text is not for root's terminal; any
// other error quoted, as it may carry text from the other end of the socket.
func daemonError(err error) string {
	if a, ok := answer(err); ok {
		return a.Code().String()
	}
	return strconv.Quote(err.Error())
}

// fixes returns what is wrong on this machine that root can set right: Podman
// or newuidmap missing, and the lowest of ports, the host ports that the
// daemon says the containers publish, below the lowest port a process
// without root may listen on. A missing package on a system that rootfix has
// no command for, as one without /etc/os-release, and a port above
// rootfix.LastPrivilegedPort, are fixed by hand.
func (c *invocation) fixes(ports []uint32) ([]rootfix.Fix, error) {
	low, err := lowestPort(ports)
	if err != nil {
		return nil, err
	}
	var fixes []rootfix.Fix
	for _, p := range []struct {
		program string
		pkg     rootfix.Package
		check   string
	}{
		{"podman", rootfix.Podman, "Podman"},
		{"newuidmap", rootfix.Uidmap, "User namespaces"},
	} {
		if _, err := c.env.LookPath(p.program); err == nil {
			continue
		}
		osRelease, err := c.osRelease()
		if err != nil {
			return nil, err
		}
		fix := rootfix.Fix{Check: p.check, Found: p.program + " is not installed"}
		var ok bool
		if fix.Commands, ok = rootfix.InstallCommands(osRelease, p.pkg); !ok {
			fix.ByHand = "no command for this system: install it yourself"
		}
		fixes = append(fixes, fix)
	}
	if low == 0 {
		return fixes, nil
	}
	text, err := c.readFile(portStartPath)
	if err != nil {
		return nil, fmt.Errorf("read the lowest port a process without root may listen on: %w", err)
	}
	start, err := strconv.ParseUint(strings.TrimSpace(string(text)), 10, 16)
	if err != nil {
		return nil, fmt.Errorf("read the lowest port a process without root may listen on from %s: %w", portStartPath, err)
	}
	if uint64(low) >= start {
		return fixes, nil
	}
	fix := rootfix.Fix{
		Check: "Low ports",
		Found: fmt.Sprintf("port %d is below %d, the lowest a process without root may listen on; the change applies to every account", low, start),
	}
	if low > rootfix.LastPrivilegedPort {
		fix.ByHand = fmt.Sprintf("above %d: lower the limit yourself", rootfix.LastPrivilegedPort)
	} else if fix.Commands, err = rootfix.PortCommands(low); err != nil {
		return nil, err
	}
	return append(fixes, fix), nil
}

// deviceFixes returns what root does to give this machine's containers the
// devices of records, the shares the daemon lists. Each runs through
// devices.ShareFromProto; one that fails is said, by its error, which never
// holds the value that failed, and is left out, so that what it gave is taken
// back. The plan (devices.PlanFix) is from what fix reads itself: the
// devices, the host, and the rules file, empty when there is none.
func (c *invocation) deviceFixes(records []*pb.DeviceRecord) ([]rootfix.Fix, error) {
	var shares []devices.Share
	for _, r := range records {
		s, err := devices.ShareFromProto(r)
		if err != nil {
			fmt.Fprintf(c.out, "Devices: a device the daemon sent: %v\n", err)
			continue
		}
		shares = append(shares, s)
	}
	list, err := devices.Read(c.env.FS)
	if err != nil {
		return nil, err
	}
	host, err := devices.ReadHost(c.env.FS, c.env.ACL)
	if err != nil {
		return nil, err
	}
	current, err := c.readFile(devices.RulesPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", devices.RulesPath, err)
	}
	osRelease, err := c.osRelease()
	if err != nil {
		return nil, err
	}
	_, setfaclErr := c.env.LookPath(setfaclPath)
	_, ctkErr := c.env.LookPath("nvidia-ctk")
	plan := devices.PlanFix(shares, list, host, current)
	return rootfix.DeviceFixes(plan, osRelease, host.Group != 0, setfaclErr == nil, ctkErr == nil), nil
}

// readFile reads the machine's file at path, an absolute path, through
// env.FS.
func (c *invocation) readFile(path string) ([]byte, error) {
	return fs.ReadFile(c.env.FS, strings.TrimPrefix(path, "/"))
}

// osRelease reads /etc/os-release, which says what system this is: nil on a
// system with none, which rootfix knows no command for.
func (c *invocation) osRelease() ([]byte, error) {
	text, err := c.readFile(osReleasePath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read what system this is: %w", err)
	}
	return text, nil
}

// lowestPort returns the lowest of ports, which the daemon sent as uint32s,
// or 0 for none. A port that is not from 1 to 65535 is an error, before it
// could be narrowed to a different port.
func lowestPort(ports []uint32) (uint16, error) {
	var low uint16
	for _, p := range ports {
		if p == 0 || p > math.MaxUint16 {
			return 0, fmt.Errorf("the daemon listed the port %d, which is not from 1 to 65535", p)
		}
		if low == 0 || uint16(p) < low {
			low = uint16(p)
		}
	}
	return low, nil
}
