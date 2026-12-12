package devices

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
)

// The SELinux booleans that let a container open a device it is given:
// useDRI for a GPU's render node, and useDevices for every other node, an
// NVIDIA GPU's CDI devices and /dev/kfd.
const (
	useDevices = "container_use_devices"
	useDRI     = "container_use_dri_devices"
)

// Host is what a node's host gives containers of its devices.
type Host struct {
	Group     uint32          // the ID of Group; 0 when the host has no such group
	CDI       string          // the text of every CDI spec, in /etc/cdi and /var/run/cdi
	Enforcing bool            // SELinux enforces its policy
	Booleans  map[string]bool // the SELinux booleans for devices that are on, by name
	// acl reads a node's access ACL, as ReadACL does.
	acl func(path string) ([]byte, error)
}

// ReadHost reads the host whose root is sys: /etc/group, the CDI specs, and
// SELinux's state and booleans. acl, ReadACL on a node, reads a node's ACL.
func ReadHost(sys fs.FS, acl func(path string) ([]byte, error)) (Host, error) {
	h := Host{Booleans: map[string]bool{}, acl: acl}
	groups, err := fs.ReadFile(sys, "etc/group")
	if err != nil {
		return Host{}, fmt.Errorf("devices: read /etc/group: %w", err)
	}
	if h.Group, err = GroupID(groups); err != nil {
		return Host{}, err
	}
	for _, dir := range []string{"etc/cdi", "var/run/cdi"} {
		entries, err := fs.ReadDir(sys, dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return Host{}, fmt.Errorf("devices: list /%s: %w", dir, err)
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			spec, err := fs.ReadFile(sys, path.Join(dir, e.Name()))
			if err != nil {
				return Host{}, fmt.Errorf("devices: read a CDI spec: %w", err)
			}
			h.CDI += string(spec)
		}
	}
	enforce, ok, err := firstField(sys, "sys/fs/selinux/enforce")
	if err != nil {
		return Host{}, err
	}
	h.Enforcing = ok && enforce == "1"
	for _, name := range []string{useDevices, useDRI} {
		value, ok, err := firstField(sys, "sys/fs/selinux/booleans/"+name)
		if err != nil {
			return Host{}, err
		}
		if ok {
			h.Booleans[name] = value == "1"
		}
	}
	return h, nil
}

// GroupID returns Group's ID in groups, the text of /etc/group: 0 when it
// has none.
func GroupID(groups []byte) (uint32, error) {
	for line := range strings.Lines(string(groups)) {
		fields := strings.Split(strings.TrimSpace(line), ":")
		if len(fields) < 3 || fields[0] != Group {
			continue
		}
		id, err := strconv.ParseUint(fields[2], 10, 32)
		if err != nil {
			return 0, fmt.Errorf("devices: /etc/group gives %s the ID %q: %w", Group, fields[2], err)
		}
		return uint32(id), nil
	}
	return 0, nil
}

// firstField returns the first word of the file at name, as SELinux's files
// begin with their state; ok is false when there is no such file.
func firstField(sys fs.FS, name string) (field string, ok bool, err error) {
	text, err := fs.ReadFile(sys, name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("devices: read /%s: %w", name, err)
	}
	fields := strings.Fields(string(text))
	if len(fields) == 0 {
		return "", true, nil
	}
	return fields[0], true, nil
}

// The parts of the kernel's system.posix_acl_access attribute: a version,
// then entries of a tag, permissions and an ID, all little-endian.
const (
	aclVersion   = 2
	aclEntrySize = 8
	aclUser      = 0x02 // a named user's entry
	aclGroup     = 0x08 // a named group's entry
	aclMask      = 0x10 // the most that any named entry or the owning group gets
	aclRW        = 6    // read 4, write 2
)

// aclRecord is one entry of a node's ACL.
type aclRecord struct {
	tag, perm uint16
	id        uint32
}

// entries reads node's ACL: none if it has none. Its error, a line of the
// fix, names the node.
func (h Host) entries(node string) ([]aclRecord, error) {
	acl, err := h.acl(node)
	if err != nil {
		return nil, fmt.Errorf("can't read %s's ACL: %w", node, err)
	}
	if acl == nil {
		return nil, nil
	}
	if len(acl) < 4 || (len(acl)-4)%aclEntrySize != 0 || binary.LittleEndian.Uint32(acl) != aclVersion {
		return nil, fmt.Errorf("can't read %s's ACL: malformed", node)
	}
	var entries []aclRecord
	for e := acl[4:]; len(e) > 0; e = e[aclEntrySize:] {
		entries = append(entries, aclRecord{binary.LittleEndian.Uint16(e), binary.LittleEndian.Uint16(e[2:]), binary.LittleEndian.Uint32(e[4:])})
	}
	return entries, nil
}

// Granted says whether node gives Group read and write through its ACL: an
// entry for Group, and the mask, if there is one, both allow them. A host
// with no such group grants nothing. Its error, a line of the fix, names the
// node.
func (h Host) Granted(node string) (bool, error) {
	if h.Group == 0 {
		return false, nil
	}
	entries, err := h.entries(node)
	if err != nil {
		return false, err
	}
	group, mask := false, true
	for _, e := range entries {
		switch e.tag {
		case aclGroup:
			if e.id == h.Group && e.perm&aclRW == aclRW {
				group = true
			}
		case aclMask:
			mask = e.perm&aclRW == aclRW
		}
	}
	return group && mask, nil
}

// OnlyGroup says whether Group's is the only named entry of node's ACL, so
// that taking it away leaves the ACL nothing to hold: setfacl -x would leave
// the mask, and the node an extended ACL still.
func (h Host) OnlyGroup(node string) (bool, error) {
	entries, err := h.entries(node)
	if err != nil {
		return false, err
	}
	return !slices.ContainsFunc(entries, func(e aclRecord) bool {
		return e.tag == aclUser || (e.tag == aclGroup && e.id != h.Group)
	}), nil
}

// Lack is what a host lacks for a container to open a device.
type Lack struct {
	Nodes    []string // the nodes that don't grant Group read and write
	CDI      bool     // no CDI spec names the NVIDIA GPU
	Booleans []string // the SELinux booleans that are off, sorted
}

// None says whether the host lacks nothing.
func (l Lack) None() bool { return l.Nodes == nil && !l.CDI && l.Booleans == nil }

// Lacks returns what h lacks for a container to open d: the nodes that
// don't grant Group access, a CDI spec that names d's GPU, and, under an
// enforcing SELinux, each boolean d's nodes need that is off.
func (h Host) Lacks(d Device) (Lack, error) {
	var l Lack
	need := map[string]bool{}
	for _, n := range d.Nodes {
		granted, err := h.Granted(n.Path)
		if err != nil {
			return Lack{}, err
		}
		if !granted {
			l.Nodes = append(l.Nodes, n.Path)
		}
		if isRender(n) {
			need[useDRI] = true
		} else {
			need[useDevices] = true
		}
	}
	if d.CDI != "" {
		l.CDI = !strings.Contains(h.CDI, strings.TrimPrefix(d.CDI, cdiPrefix))
		need[useDevices] = true
	}
	if h.Enforcing {
		for _, b := range []string{useDevices, useDRI} {
			if need[b] && !h.Booleans[b] {
				l.Booleans = append(l.Booleans, b)
			}
		}
	}
	return l, nil
}

// NamespaceID returns the ID that the host's group gid has in a user
// namespace whose gid_map is gidMap, lines of "inside host count"; any other
// line, as a warning on stderr, is skipped. ok is false when the map doesn't
// hold gid.
func NamespaceID(gidMap []byte, gid uint32) (id uint32, ok bool) {
	for line := range strings.Lines(string(gidMap)) {
		n, ok := mapLine(line)
		if !ok {
			continue
		}
		inside, host, count := n[0], n[1], n[2]
		if uint64(gid) >= host && uint64(gid) < host+count {
			return uint32(inside + uint64(gid) - host), true
		}
	}
	return 0, false
}

// mapLine returns the three numbers of a gid_map line; ok is false for a line
// that isn't one.
func mapLine(line string) (n [3]uint64, ok bool) {
	fields := strings.Fields(line)
	if len(fields) != 3 {
		return n, false
	}
	for i, f := range fields {
		v, err := strconv.ParseUint(f, 10, 32)
		if err != nil {
			return n, false
		}
		n[i] = v
	}
	return n, true
}
