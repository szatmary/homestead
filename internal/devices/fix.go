package devices

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// The rules file and its rules. Each rule only adds Group's ACL entry to the
// nodes it matches: a node's owner, group and mode never change.
const (
	rulesHeader = "# Written by homestead fix, which writes the whole file each time.\n"
	ruleStart   = `ACTION!="remove", ENV{DEVNAME}=="?*", `
	ruleEnd     = `, RUN+="/usr/bin/setfacl -m g:` + Group + `:rw $devnode"`
)

// kfdDir is /dev/kfd's directory in sysfs.
const kfdDir = "/sys/devices/virtual/kfd/kfd"

// Fix is what sudo homestead fix does for a node's shares (PlanFix).
type Fix struct {
	// Gives holds each share that gives its device, and Lines say why each
	// other share gives nothing, or what couldn't be read, each in the order
	// of the shares' names.
	Gives []Give
	Lines []string
	// Rules is the rules file's new text; nil when the file is right
	// already.
	Rules []byte
	// Trigger holds the /sys/devices/… paths of the devices whose nodes lack
	// the entry, for udev to run their rules again.
	Trigger []string
	// Revoke holds the /dev nodes whose entry is to go: no share gives
	// their device.
	Revoke []string
	// Bare holds those of Revoke whose ACL holds no other named entry: they
	// are left with none at all, not with a mask alone.
	Bare []string
	// CDI holds the UUIDs, "GPU-…", of the NVIDIA GPUs that no CDI spec
	// names.
	CDI []string
	// Booleans holds the SELinux booleans to turn on, sorted.
	Booleans []string
}

// Give is a share that gives its device, and the line that says what it
// gives: "gpu: give Homestead's containers the Intel GPU (pci0000:00/…)".
type Give struct {
	Share, Line string
}

// PlanFix plans what sudo homestead fix does for shares, those that this
// node's containers name, on a host whose devices are list, as the fix read
// them itself, and whose rules file holds current, empty when there is none:
//   - each share whose device is here once, and can be shared, gives it: a
//     line of Gives that names the device, and a rule for its nodes, if it
//     has any (an NVIDIA GPU without DRM's has none: its CDI spec gives it).
//     Any other share gets a line that says why it gives nothing;
//   - each device given whose nodes lack the entry is triggered, and its
//     CDI spec and SELinux booleans are made, if it lacks them;
//   - each node that has the entry, of a device that no share gives, has it
//     revoked: a refused device's withheld nodes too.
//
// A share that fails Check, or a node whose ACL can't be read, gets a line
// that says so, and nothing more.
func PlanFix(shares []Share, list []Device, h Host, current []byte) Fix {
	var f Fix
	var rules strings.Builder
	given := map[string]bool{}     // the paths of the devices that a share gives
	held := map[string]bool{}      // their nodes, which keep the entry, and the nodes looked at for revokes
	triggered := map[string]bool{} // the paths in f.Trigger
	booleans := map[string]bool{}
	for _, s := range slices.SortedFunc(slices.Values(shares), func(a, b Share) int { return strings.Compare(a.Name, b.Name) }) {
		if err := s.Check(); err != nil {
			f.Lines = append(f.Lines, err.Error())
			continue
		}
		d, err := s.Find(list)
		switch {
		case errors.Is(err, ErrAbsent):
			f.Lines = append(f.Lines, s.Name+": not plugged in here")
			continue
		case err != nil:
			f.Lines = append(f.Lines, err.Error())
			continue
		}
		given[d.Path] = true
		for _, n := range d.Nodes {
			held[n.Path] = true
		}
		f.Gives = append(f.Gives, Give{
			Share: s.Name,
			Line:  fmt.Sprintf("%s: give Homestead's containers the %s (%s)", s.Name, d.Name, identity(s)),
		})
		if matches := rule(s, d); matches != nil {
			rules.WriteString("\n# " + s.Name + "\n")
			for _, m := range matches {
				rules.WriteString(ruleStart + m + ruleEnd + "\n")
			}
		}
		lack, err := h.Lacks(d)
		if err != nil {
			f.Lines = append(f.Lines, err.Error())
			continue
		}
		for _, t := range triggers(d, lack.Nodes) {
			if !triggered[t] {
				triggered[t] = true
				f.Trigger = append(f.Trigger, t)
			}
		}
		if lack.CDI {
			f.CDI = append(f.CDI, strings.TrimPrefix(d.CDI, cdiPrefix))
		}
		for _, b := range lack.Booleans {
			booleans[b] = true
		}
	}
	for _, d := range list {
		if given[d.Path] {
			continue
		}
		for _, n := range slices.Concat(d.Nodes, d.Withheld) {
			if held[n.Path] {
				continue
			}
			held[n.Path] = true
			granted, err := h.Granted(n.Path)
			switch {
			case err != nil:
				f.Lines = append(f.Lines, err.Error())
			case granted:
				f.Revoke = append(f.Revoke, n.Path)
				bare, err := h.OnlyGroup(n.Path)
				if err != nil {
					f.Lines = append(f.Lines, err.Error())
				} else if bare {
					f.Bare = append(f.Bare, n.Path)
				}
			}
		}
	}
	for b := range booleans {
		f.Booleans = append(f.Booleans, b)
	}
	slices.Sort(f.Booleans)
	// With no rule to write, a machine with no file needs none.
	if want := rulesHeader + rules.String(); (rules.Len() > 0 || len(current) > 0) && want != string(current) {
		f.Rules = []byte(want)
	}
	return f
}

// rule returns the match keys of the rules that give the nodes of d, the
// device s shares, each a line of its own; nil for a device with no node to
// give, as an NVIDIA GPU without DRM's nodes, which CDI gives alone:
//   - a USB device's nodes of usbSubsystems, and, of an optical drive, those
//     of each of opticalNodes that it has, by its serial number, or by its
//     port, with its IDs;
//   - any other device's nodes in its directory, of their subsystems: for a
//     GPU, its render nodes; for an AMD GPU, /dev/kfd as well.
func rule(s Share, d Device) []string {
	var usb string // the match of the USB device
	switch {
	case s.Serial != "":
		usb = fmt.Sprintf(`ATTRS{idVendor}=="%s", ATTRS{idProduct}=="%s", ATTRS{serial}=="%s"`, s.Vendor, s.Product, s.Serial)
	case s.Port != "":
		usb = fmt.Sprintf(`KERNELS=="%s", ATTRS{idVendor}=="%s", ATTRS{idProduct}=="%s"`, s.Port, s.Vendor, s.Product)
	}
	if usb != "" {
		lines := []string{`SUBSYSTEM=="` + strings.Join(usbSubsystems, "|") + `", ` + usb}
		for _, o := range opticalNodes {
			if slices.ContainsFunc(d.Nodes, func(n Node) bool { return n.Subsystem == o.subsystem }) {
				lines = append(lines, `SUBSYSTEM=="`+o.subsystem+`", `+o.match+`, `+usb)
			}
		}
		return lines
	}
	var subsystems []string
	for _, n := range d.Nodes {
		if n != kfd && !slices.Contains(subsystems, n.Subsystem) {
			subsystems = append(subsystems, n.Subsystem)
		}
	}
	if subsystems == nil {
		return nil
	}
	match := `SUBSYSTEM=="` + strings.Join(subsystems, "|") + `"`
	if d.Kind == KindGPU {
		match += `, KERNEL=="renderD*"`
	}
	lines := []string{fmt.Sprintf(`%s, DEVPATH=="/devices/%s|/devices/%s/*"`, match, s.Path, s.Path)}
	if slices.Contains(d.Nodes, kfd) {
		lines = append(lines, `SUBSYSTEM=="kfd", KERNEL=="kfd"`)
	}
	return lines
}

// identity says how s names its device: "0bda:2838, serial 00000001",
// "0bda:2838, port 1-1.3", or its path.
func identity(s Share) string {
	switch {
	case s.Serial != "":
		return fmt.Sprintf("%s:%s, serial %s", s.Vendor, s.Product, s.Serial)
	case s.Port != "":
		return fmt.Sprintf("%s:%s, port %s", s.Vendor, s.Product, s.Port)
	}
	return s.Path
}

// triggers returns the sysfs paths to trigger for d, whose nodes lacking
// lack the entry: d's own, and /dev/kfd's, which is in no GPU's directory.
func triggers(d Device, lacking []string) []string {
	var paths []string
	if slices.ContainsFunc(lacking, func(n string) bool { return n != kfd.Path }) {
		paths = append(paths, "/sys/devices/"+d.Path)
	}
	if slices.Contains(lacking, kfd.Path) {
		paths = append(paths, kfdDir)
	}
	return paths
}
