package cli

import (
	"context"
	"errors"
	"flag"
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
// machine, from what is missing, what its containers publish, the devices
// they use, and the folders of its shares, shows the files and commands,
// and writes and runs them once the user agrees, or at once with --yes. It
// writes and runs only what rootfix builds: the daemon tells it port
// numbers, devices and folders, which it checks, and nothing else. A
// machine that is not Linux, a Mac, has only Podman and its network folders
// to fix.
func (c *invocation) fix(args []string) error {
	var yes bool
	d, _, err := c.localDaemon("fix", args, NoOperand, func(flags *flag.FlagSet) {
		flags.BoolVar(&yes, "yes", false, "run the commands without asking")
	})
	if err != nil {
		return err
	}
	defer d.close()
	if !c.env.Root {
		return errors.New("homestead fix needs root: run " + doctor.FixCommand)
	}
	fixes, err := c.systemFixes(d)
	if err != nil {
		return err
	}
	// A step's Reported error: the next step runs all the same.
	said, reported := c.applyFixes(fixes, yes)
	if reported != nil && !errors.Is(reported, ErrReported) {
		return reported
	}
	saidFolders, err := c.fixShareFolders(d, yes)
	if err != nil && !errors.Is(err, ErrReported) {
		return err
	}
	if !said && !saidFolders {
		fmt.Fprintln(c.out, nothingToFix)
	}
	return errors.Join(reported, err)
}

// systemFixes returns what root can set right on this machine, past its
// network folders: on Linux, packages, low ports and devices (linuxFixes); on
// a Mac, Podman (macFixes).
func (c *invocation) systemFixes(d *daemonClient) ([]rootfix.Fix, error) {
	if c.env.Linux {
		return c.linuxFixes(d)
	}
	return c.macFixes()
}

// linuxFixes returns what Linux needs: packages, low ports and devices.
func (c *invocation) linuxFixes(d *daemonClient) ([]rootfix.Fix, error) {
	fixes, err := c.packageFixes()
	if err != nil {
		return nil, err
	}
	ports, err := d.local.Ports(context.Background(), &pb.LocalServicePortsRequest{})
	if err == nil {
		more, err := c.portFixes(ports.GetPorts())
		if err != nil {
			return nil, err
		}
		fixes = append(fixes, more...)
	} else {
		fmt.Fprintf(c.out, "This machine's daemon didn't list its containers' ports (%s), so they aren't checked.\n", daemonError(err))
	}
	shares, err := d.local.Devices(context.Background(), &pb.LocalServiceDevicesRequest{})
	if err == nil {
		more, err := c.deviceFixes(shares.GetShares())
		if err != nil {
			return nil, err
		}
		fixes = append(fixes, more...)
	} else {
		fmt.Fprintf(c.out, "This machine's daemon didn't list its devices (%s), so none are fixed.\n", daemonError(err))
	}
	return fixes, nil
}

// macFixes returns the fix of a Mac with no Podman at rootfix.MacPodmanPath,
// which runs the services container of a leader-eligible Mac: Podman's own
// installer (rootfix.MacPodmanCommands).
func (c *invocation) macFixes() ([]rootfix.Fix, error) {
	_, err := fs.Stat(c.env.FS, strings.TrimPrefix(rootfix.MacPodmanPath, "/"))
	switch {
	case err == nil:
		return nil, nil
	case !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("look for Podman: %w", err)
	}
	return []rootfix.Fix{{Check: doctor.PodmanCheck, Found: "podman is not installed", Commands: rootfix.MacPodmanCommands()}}, nil
}

// applyFixes shows fixes, and writes their files and runs their commands
// once the user agrees, or at once with yes. It reports whether it had
// anything to say.
func (c *invocation) applyFixes(fixes []rootfix.Fix, yes bool) (bool, error) {
	if len(fixes) == 0 {
		return false, nil
	}
	runnable := false
	var byHand []error // what a person does, by check
	for _, f := range fixes {
		fmt.Fprintf(c.out, "%s: %s\n", f.Check, f.Found)
		if f.ByHand != "" {
			fmt.Fprintf(c.out, "  %s\n", f.ByHand)
			byHand = append(byHand, fmt.Errorf("%s: %s", f.Check, f.ByHand))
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
	case !runnable && len(byHand) > 0:
		return true, Reported(errors.Join(byHand...))
	case !runnable: // what was found is all there is to say
		return true, nil
	}
	if agreed, err := c.agree("Run these?", yes); !agreed || err != nil {
		return true, err
	}
	for _, f := range fixes {
		for _, file := range f.Files {
			if err := c.env.WriteFile(file.Path, file.Text, file.Mode); err != nil {
				return true, fmt.Errorf("write %s: %w", file.Path, err)
			}
		}
		if err := c.runCommands(f.Commands); err != nil {
			return true, err
		}
	}
	return true, nil
}

// agree asks question, and reports whether the user agrees: at once, with
// --yes, and never with no terminal to ask on, which it says, and returns
// as a Reported error. An answer that isn't yes runs nothing, which it
// says.
func (c *invocation) agree(question string, yes bool) (bool, error) {
	if yes {
		return true, nil
	}
	if !c.env.IsTerminal {
		fmt.Fprintln(c.out, "No terminal to confirm on, so nothing was run.")
		return false, Reported(errors.New("no terminal to confirm on, so nothing was run"))
	}
	fmt.Fprint(c.out, question+" [y/N] ")
	reply, err := c.readLine("the answer to whether to run the commands")
	if err != nil {
		return false, err
	}
	if reply = strings.ToLower(reply); reply != "y" && reply != "yes" {
		fmt.Fprintln(c.out, "Nothing was run.")
		return false, nil
	}
	return true, nil
}

// runCommands runs commands in order, and stops at the first that fails.
func (c *invocation) runCommands(commands [][]string) error {
	for _, command := range commands {
		if err := c.env.Run(context.Background(), command, c.out); err != nil {
			return fmt.Errorf("%s failed: %w", doctor.CommandLine(command), err)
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

// packageFixes returns the packages missing on this machine that root
// can install: Podman and newuidmap. One on a system that rootfix has no
// command for, as one without /etc/os-release, is installed by hand.
func (c *invocation) packageFixes() ([]rootfix.Fix, error) {
	var fixes []rootfix.Fix
	for _, p := range []struct {
		program string
		pkg     rootfix.Package
		check   string
	}{
		{"podman", rootfix.Podman, doctor.PodmanCheck},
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
	return fixes, nil
}

// portFixes returns the fix of the lowest of ports, the host ports that the
// daemon says the containers publish, below the lowest port a process
// without root may listen on; or, with none below 1024, the limit an
// earlier fix lowered, which goes back to the system's (portReset). A port
// above rootfix.LastPrivilegedPort is fixed by hand.
func (c *invocation) portFixes(ports []uint32) ([]rootfix.Fix, error) {
	low, err := lowestPort(ports)
	if err != nil {
		return nil, err
	}
	var fixes []rootfix.Fix
	if low == 0 || low > rootfix.LastPrivilegedPort {
		reset, err := c.portReset()
		if err != nil {
			return nil, err
		}
		if reset != nil {
			fixes = append(fixes, *reset)
		}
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

// portReset returns the fix that takes away the limit an earlier fix
// lowered, which no container needs now, if its file is there; nil if not.
func (c *invocation) portReset() (*rootfix.Fix, error) {
	switch _, err := fs.Stat(c.env.FS, strings.TrimPrefix(rootfix.PortFile, "/")); {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("check %s: %w", rootfix.PortFile, err)
	}
	return &rootfix.Fix{
		Check:    "Low ports",
		Found:    "no container needs a port below 1024 now; the limit goes back to the system's",
		Commands: rootfix.PortResetCommands(),
	}, nil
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
