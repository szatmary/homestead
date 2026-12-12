package rootfix

import (
	"slices"
	"strings"

	"github.com/szatmary/homestead/internal/devices"
)

// devicesCheck is the check that every device fix belongs to.
const devicesCheck = "Devices"

// DeviceFixes returns what root does for f, the plan of a host's shares,
// whose OS osRelease describes: group says the host has the device group,
// setfacl that /usr/bin/setfacl is there, and nvidiaCtk that NVIDIA's
// nvidia-ctk is. Without the group it says so alone: install makes it.
// Otherwise, in order:
//   - each of f's lines, as found;
//   - what each share gives, only if anything below is to be done;
//   - installing setfacl, which the rules run, if it is missing and the
//     rules file or a node's entry is to change;
//   - the rules file, and udev's reload, triggers and revokes;
//   - generating the CDI spec, for each NVIDIA GPU that none names;
//   - turning on SELinux's booleans.
func DeviceFixes(f devices.Fix, osRelease []byte, group, setfacl, nvidiaCtk bool) []Fix {
	if !group {
		return []Fix{{Check: devicesCheck, Found: "no group " + devices.Group, ByHand: "sudo homestead install"}}
	}
	var acts []Fix
	if f.Rules != nil || f.Trigger != nil || f.Revoke != nil {
		if !setfacl {
			fix := Fix{Check: devicesCheck, Found: "setfacl is not installed"}
			var ok bool
			if fix.Commands, ok = InstallCommands(osRelease, Acl); !ok {
				fix.ByHand = "install your distribution's acl package"
			}
			acts = append(acts, fix)
		}
		fix := Fix{Check: devicesCheck, Found: "access left on devices no longer in containers"}
		if f.Gives != nil {
			names := make([]string, len(f.Gives))
			for i, g := range f.Gives {
				names[i] = g.Share
			}
			fix.Found = "rules for " + strings.Join(names, ", ")
		}
		if f.Rules != nil {
			fix.Files = []File{{Path: devices.RulesPath, Text: f.Rules, Mode: 0o644}}
		}
		fix.Commands = [][]string{{"udevadm", "control", "--reload"}}
		for _, path := range f.Trigger {
			fix.Commands = append(fix.Commands, []string{"udevadm", "trigger", "--action=change", "--parent-match=" + path})
		}
		for _, node := range f.Revoke {
			if slices.Contains(f.Bare, node) {
				fix.Commands = append(fix.Commands, []string{"setfacl", "-b", node})
			} else {
				fix.Commands = append(fix.Commands, []string{"setfacl", "-x", "g:" + devices.Group, node})
			}
		}
		acts = append(acts, fix)
	}
	for _, uuid := range f.CDI {
		fix := Fix{Check: devicesCheck, Found: "no CDI spec names " + uuid}
		if nvidiaCtk {
			fix.Commands = [][]string{{"nvidia-ctk", "cdi", "generate", "--output=/etc/cdi/nvidia.yaml"}}
		} else {
			fix.ByHand = "install NVIDIA's container toolkit: https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html"
		}
		acts = append(acts, fix)
	}
	if f.Booleans != nil {
		fix := Fix{Check: devicesCheck, Found: "SELinux keeps containers from devices: applies to every container here"}
		for _, b := range f.Booleans {
			fix.Commands = append(fix.Commands, []string{"setsebool", "-P", b, "on"})
		}
		acts = append(acts, fix)
	}
	var fixes []Fix
	for _, line := range f.Lines {
		fixes = append(fixes, Fix{Check: devicesCheck, Found: line})
	}
	if acts != nil {
		for _, g := range f.Gives {
			fixes = append(fixes, Fix{Check: devicesCheck, Found: g.Line})
		}
	}
	return append(fixes, acts...)
}
