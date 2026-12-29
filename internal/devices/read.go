package devices

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

// devicesDir is sysfs's tree of devices, which each Device.Path is relative
// to.
const devicesDir = "sys/devices"

// The reasons a device can't be shared.
const (
	reasonDisk     = "a disk"
	reasonInput    = "a keyboard or mouse"
	reasonWatchdog = "it can restart this machine"
	reasonRTC      = "it sets the clock"
	reasonKeys     = "it holds this machine's keys"
	reasonPower    = "it controls this machine's power"
	reasonBoot     = "a write can stop this machine booting"
	reasonVFIO     = "it hands over a whole PCI device"
	reasonConsole  = "this machine's console"
	reasonNoRender = "no render node"
)

// refusedNodes are the nodes refused, with why: every node of a subsystem,
// as "rtc", or one node of a subsystem by its name, as "misc/vcio". The disks
// of block and scsi_generic, the console, and the misc watchdogs are refused
// by what their names start with (refusal).
var refusedNodes = map[string]string{
	"nvme":         reasonDisk,
	"nvme-generic": reasonDisk,
	"input":        reasonInput,
	"hidraw":       reasonInput,
	"usbmisc":      reasonInput,
	"watchdog":     reasonWatchdog,
	"rtc":          reasonRTC,
	"tpm":          reasonKeys,
	"tpmrm":        reasonKeys,
	"mei":          reasonPower,
	"ipmi":         reasonPower,
	"mtd":          reasonBoot,
	"vfio":         reasonVFIO,
	"vfio-dev":     reasonVFIO,
	// A Raspberry Pi's firmware mailbox, which can program its one-time
	// memory, boot mode included, and its key services in that memory.
	"misc/vcio":              reasonBoot,
	"misc/vcio_crypto":       reasonKeys,
	"misc/vcio_provisioning": reasonKeys,
}

// usbSubsystems are the subsystems of a USB device's nodes that a share
// gives: the bus node, and the nodes of its drivers. An optical drive's nodes
// are given too (opticalNodes).
var usbSubsystems = []string{"usb", "tty", "video4linux", "sound", "dvb", "gpio", "i2c-dev", "spidev"}

// opticalNode is a subsystem of an optical drive's nodes, with the udev match
// that keeps a rule to the drive's nodes of it, as refusal does.
type opticalNode struct{ subsystem, match string }

// opticalNodes are an optical drive's: a block node named sr, and a SCSI
// generic node whose SCSI type is 5. refusal refuses every other node of
// these subsystems.
var opticalNodes = []opticalNode{
	{"block", `KERNEL=="sr*"`},
	{"scsi_generic", `ATTR{device/type}=="5"`},
}

// optical says whether n, a node that refusal passes, is an optical drive's.
func optical(n Node) bool {
	return slices.ContainsFunc(opticalNodes, func(o opticalNode) bool { return o.subsystem == n.Subsystem })
}

// subsystemKinds are the kinds that a node's subsystem makes its device; any
// other is KindOther, but for those that kind names (node.kind).
var subsystemKinds = map[string]Kind{
	"accel":       KindAccelerator,
	"tty":         KindSerial,
	"gpio":        KindGPIO,
	"i2c-dev":     KindI2C,
	"spidev":      KindSPI,
	"video4linux": KindVideo,
	"sound":       KindSound,
	"dvb":         KindTVTuner,
	"dma_heap":    KindDMAHeap,
}

// cdiPrefix is what an NVIDIA GPU's CDI name holds before its UUID.
const cdiPrefix = "nvidia.com/gpu="

// kfd is the node that AMD's GPUs share for ROCm, which is in no GPU's
// directory: an AMD GPU gives it beside its render node.
var kfd = Node{Path: "/dev/kfd", Subsystem: "kfd"}

// Read lists the devices of the machine whose root is sys, from sysfs,
// without root: the devices behind the nodes in sys/dev/char and
// sys/dev/block, and the NVIDIA GPUs in proc/driver/nvidia/gpus, sorted by
// Path. An entry that goes as it is read, as a device that is unplugged, is
// left out; a machine with no sys/dev/char has none.
func Read(sys fs.FS) ([]Device, error) {
	r := &reader{sys: sys, usb: map[string]bool{}}
	active, _, err := r.text("sys/class/tty/console/active")
	if err != nil {
		return nil, err
	}
	r.consoles = strings.Fields(active)
	groups := map[string]*group{} // by directory
	for _, dir := range []string{"sys/dev/char", "sys/dev/block"} {
		entries, err := fs.ReadDir(sys, dir)
		if gone(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("devices: list /%s: %w", dir, err)
		}
		for _, e := range entries {
			n, listed, err := r.node(path.Join(dir, e.Name()))
			if err != nil {
				return nil, err
			}
			if !listed {
				continue
			}
			key, usb, err := r.groupOf(n)
			if err != nil {
				return nil, err
			}
			g := groups[key]
			if g == nil {
				g = &group{dir: key, usb: usb}
				groups[key] = g
			}
			g.nodes = append(g.nodes, n)
		}
	}
	var list []Device
	for _, g := range groups {
		d, listed, err := r.device(g)
		if err != nil {
			return nil, err
		}
		if !listed {
			continue
		}
		if d.Refused != "" {
			for _, n := range g.nodes {
				if !n.dropped {
					d.Withheld = append(d.Withheld, n.Node)
				}
			}
		}
		list = append(list, d)
	}
	if list, err = r.nvidia(list); err != nil {
		return nil, err
	}
	for i, d := range list {
		if d.Kind == KindGPU && d.Refused == "" && d.CDI == "" && !slices.ContainsFunc(d.Nodes, isRender) {
			list[i].Refused, list[i].Withheld, list[i].Nodes = reasonNoRender, d.Nodes, nil
		}
	}
	slices.SortFunc(list, func(a, b Device) int { return strings.Compare(a.Path, b.Path) })
	return list, nil
}

// reader reads one listing.
type reader struct {
	sys      fs.FS
	consoles []string        // the ttys that are the machine's consoles
	usb      map[string]bool // whether each directory looked at is a USB device's
}

// node is a node in /dev, as Read found it.
type node struct {
	Node
	dir     string // its directory in sysfs
	refused string // why it can't be shared; "" if it can be
	// dropped says it is never given, and refuses nothing: a GPU's card
	// node, which drives the host's displays, or a node whose name holds
	// ':', which AddDevice= can't take, as a SCSI device's bsg node, which
	// its scsi_generic node stands for, or an IIO sensor's /dev/iio:device0.
	dropped bool
}

// group is the nodes of one device.
type group struct {
	dir   string // the device's directory in sysfs
	usb   bool   // it is a USB device's
	nodes []node
}

// node reads the node whose entry in sys/dev is link. listed is false for
// one that is left out: gone, virtual, a partition, or a serial port that
// is a placeholder.
func (r *reader) node(link string) (n node, listed bool, err error) {
	dir, ok, err := r.resolve(link)
	if err != nil || !ok {
		return node{}, false, err
	}
	if !strings.HasPrefix(dir, devicesDir+"/") {
		return node{}, false, fmt.Errorf("devices: /%s leads to /%s, which is not in /%s", link, dir, devicesDir)
	}
	if virtual(dir) {
		return node{}, false, nil
	}
	uevent, ok, err := r.text(dir + "/uevent")
	if err != nil || !ok {
		return node{}, false, err
	}
	name, kind := field(uevent, "DEVNAME"), field(uevent, "DEVTYPE")
	subsystem, ok, err := r.linkName(dir + "/subsystem")
	if err != nil || !ok || name == "" {
		return node{}, false, err
	}
	switch subsystem {
	case "block":
		if kind == "partition" {
			return node{}, false, nil
		}
	case "tty":
		// The kernel makes 32 ttyS ports on many PCs; those with no UART
		// behind them have the type 0, unknown.
		if typ, _, err := r.text(dir + "/type"); err != nil || typ == "0" {
			return node{}, false, err
		}
	}
	n = node{Node: Node{Path: "/dev/" + name, Subsystem: subsystem}, dir: dir}
	n.dropped = strings.Contains(name, ":") || subsystem == "drm" && !strings.HasPrefix(path.Base(name), "renderD")
	n.refused, err = r.refusal(n)
	return n, err == nil, err
}

// virtual says whether dir, a node's directory, is in sysfs's virtual
// devices, which have no hardware behind them: KVM and the DMA heaps are the
// only ones listed.
func virtual(dir string) bool {
	const virtualDir = devicesDir + "/virtual/"
	return strings.HasPrefix(dir, virtualDir) && dir != virtualDir+"misc/kvm" && !strings.HasPrefix(dir, virtualDir+"dma_heap/")
}

// refusal returns why n can't be shared; "" if it can be.
func (r *reader) refusal(n node) (string, error) {
	name := path.Base(n.Path)
	switch n.Subsystem {
	case "block":
		if !strings.HasPrefix(name, "sr") {
			return reasonDisk, nil
		}
	case "scsi_generic":
		// The SCSI type of an optical drive is 5; a type that can't be read
		// is taken as a disk's.
		typ, _, err := r.text(n.dir + "/device/type")
		if err != nil {
			return "", err
		}
		if typ != "5" {
			return reasonDisk, nil
		}
	case "misc":
		if strings.HasPrefix(name, "watchdog") {
			return reasonWatchdog, nil
		}
	case "tty":
		if slices.Contains(r.consoles, name) {
			return reasonConsole, nil
		}
	}
	if reason, ok := refusedNodes[n.Subsystem+"/"+name]; ok {
		return reason, nil
	}
	return refusedNodes[n.Subsystem], nil
}

// groupOf returns the directory of the device that n belongs to: the USB
// device it is under, if any; for a sound node, its card's device; for any
// other, the target of its device link, or its own directory when it has
// none.
func (r *reader) groupOf(n node) (dir string, usb bool, err error) {
	if dir, usb, err = r.usbAncestor(n.dir); err != nil || usb {
		return dir, usb, err
	}
	if dir, err = r.deviceOf(n.dir); err != nil {
		return "", false, err
	}
	if n.Subsystem == "sound" {
		if dir, err = r.deviceOf(dir); err != nil {
			return "", false, err
		}
	}
	if !strings.HasPrefix(dir, devicesDir+"/") {
		return "", false, fmt.Errorf("devices: the device of /%s is /%s, which is not in /%s", n.dir, dir, devicesDir)
	}
	return dir, false, nil
}

// deviceOf returns the target of dir's device link, or dir itself when it
// has none.
func (r *reader) deviceOf(dir string) (string, error) {
	target, ok, err := r.resolve(dir + "/device")
	if err != nil || !ok {
		return dir, err
	}
	return target, nil
}

// usbAncestor returns the nearest of dir and its parents that is a USB
// device: one with both idVendor and busnum.
func (r *reader) usbAncestor(dir string) (string, bool, error) {
	for d := dir; strings.HasPrefix(d, devicesDir+"/"); d = path.Dir(d) {
		usb, ok := r.usb[d]
		if !ok {
			vendor, err := r.exists(d + "/idVendor")
			if err != nil {
				return "", false, err
			}
			bus, err := r.exists(d + "/busnum")
			if err != nil {
				return "", false, err
			}
			usb = vendor && bus
			r.usb[d] = usb
		}
		if usb {
			return d, true, nil
		}
	}
	return "", false, nil
}

// device returns the device of g. listed is false for one that is left out:
// a hub, one gone, or one whose every node is dropped.
func (r *reader) device(g *group) (d Device, listed bool, err error) {
	slices.SortFunc(g.nodes, func(a, b node) int { return compareNumbers(a.Path, b.Path) })
	if g.usb {
		return r.usbDevice(g)
	}
	if d, err = r.hardware(g.dir); err != nil {
		return Device{}, false, err
	}
	d.Refused = groupRefusal(g.nodes)
	var kept, named []node // its nodes that can be given; those not dropped
	for _, n := range g.nodes {
		if !n.dropped {
			named = append(named, n)
			if n.refused == "" {
				kept = append(kept, n)
			}
		}
	}
	if slices.ContainsFunc(g.nodes, func(n node) bool { return n.Subsystem == "drm" }) {
		d.Kind, d.Name = KindGPU, gpuName(d.Vendor, d.Driver)
		if d.Refused != "" {
			return d, true, nil
		}
		for _, n := range kept {
			if n.Subsystem == "drm" {
				d.Nodes = append(d.Nodes, n.Node)
			}
		}
		if d.Driver == "amdgpu" {
			rocm, err := r.exists("sys/class/kfd/kfd")
			if err != nil {
				return Device{}, false, err
			}
			if rocm {
				d.Nodes = append(d.Nodes, kfd)
			}
		}
		return d, true, nil
	}
	if len(named) == 0 {
		return Device{}, false, nil
	}
	first := named[0] // the node that says what the device is: its first that can be given, if any
	if len(kept) > 0 {
		first = kept[0]
	}
	d.Kind, d.Name = first.kind(), Printable(path.Base(g.dir))
	if d.Refused == "" {
		for _, n := range kept {
			d.Nodes = append(d.Nodes, n.Node)
		}
	}
	return d, true, nil
}

// hardware returns what sysfs says of the device at dir, which is not a USB
// device: its path, its driver, and a PCI device's IDs.
func (r *reader) hardware(dir string) (Device, error) {
	d := Device{Path: strings.TrimPrefix(dir, devicesDir+"/")}
	var err error
	if d.Driver, _, err = r.linkName(dir + "/driver"); err != nil {
		return Device{}, err
	}
	subsystem, _, err := r.linkName(dir + "/subsystem")
	if err != nil || subsystem != "pci" {
		return d, err
	}
	for _, id := range []struct {
		file string
		to   *string
	}{{"vendor", &d.Vendor}, {"device", &d.Product}} {
		text, _, err := r.text(dir + "/" + id.file)
		if err != nil {
			return Device{}, err
		}
		*id.to = strings.ToLower(strings.TrimPrefix(text, "0x"))
	}
	return d, nil
}

// groupRefusal returns why a device with nodes can't be shared: the reason of
// its first node refused for anything but being an input device, since its
// other nodes, or its bus node, would reach what that node does; or, when
// every node is an input device's, the first one's reason. An input node
// beside others is left out, so that a UPS stays shareable as a USB device.
// It is "" when the device can be shared.
func groupRefusal(nodes []node) string {
	input, all := "", true
	for _, n := range nodes {
		switch {
		case n.dropped:
		case n.refused == "":
			all = false
		case n.refused != reasonInput:
			return n.refused
		case input == "":
			input = n.refused
		}
	}
	if all {
		return input
	}
	return ""
}

// kind returns the kind of device that n makes its device, when it is the
// device's first node: optical for an optical drive's nodes, KVM for
// /dev/kvm, and subsystemKinds' for the rest.
func (n node) kind() Kind {
	switch {
	case (n.Subsystem == "block" || n.Subsystem == "scsi_generic") && n.refused == "":
		return KindOptical
	case n.Subsystem == "misc" && path.Base(n.Path) == "kvm":
		return KindKVM
	}
	if k, ok := subsystemKinds[n.Subsystem]; ok {
		return k
	}
	return KindOther
}

// gpuName names a GPU by its PCI vendor, or by its driver.
func gpuName(vendor, driver string) string {
	switch vendor {
	case "8086":
		return "Intel GPU"
	case "1002":
		return "AMD GPU"
	case "10de":
		return "NVIDIA GPU"
	}
	return driver + " GPU"
}

// isRender says whether n is a GPU's render node.
func isRender(n Node) bool { return n.Subsystem == "drm" }

// usbDevice returns the USB device of g: a hub is left out, and a keyboard or
// mouse, by its interfaces, is refused. Its nodes are those of usbSubsystems,
// and an optical drive's.
func (r *reader) usbDevice(g *group) (Device, bool, error) {
	attrs := map[string]string{}
	for _, name := range []string{"bDeviceClass", "idVendor", "idProduct", "serial", "product"} {
		text, ok, err := r.text(g.dir + "/" + name)
		if err != nil {
			return Device{}, false, err
		}
		if !ok && (name == "idVendor" || name == "idProduct") {
			return Device{}, false, nil // gone
		}
		attrs[name] = text
	}
	if attrs["bDeviceClass"] == "09" {
		return Device{}, false, nil // a hub
	}
	d := Device{
		Kind:    KindUSB,
		Path:    strings.TrimPrefix(g.dir, devicesDir+"/"),
		Vendor:  strings.ToLower(attrs["idVendor"]),
		Product: strings.ToLower(attrs["idProduct"]),
		Serial:  marked(attrs["serial"]),
		Port:    path.Base(g.dir),
	}
	d.Name = cmp.Or(Printable(attrs["product"]), d.Port)
	interfaces, err := r.interfaces(g.dir, d.Port)
	if err != nil {
		return Device{}, false, err
	}
	if len(interfaces) > 0 {
		d.Driver = interfaces[0].driver
	}
	if slices.ContainsFunc(interfaces, func(i usbInterface) bool { return i.class == "03/01/01" || i.class == "03/01/02" }) {
		d.Refused = reasonInput // a boot keyboard or mouse
		return d, true, nil
	}
	if d.Refused = groupRefusal(g.nodes); d.Refused != "" {
		return d, true, nil
	}
	for _, n := range g.nodes {
		if n.refused == "" && !n.dropped && (slices.Contains(usbSubsystems, n.Subsystem) || optical(n.Node)) {
			d.Nodes = append(d.Nodes, n.Node)
		}
	}
	return d, true, nil
}

// usbInterface is one interface of a USB device.
type usbInterface struct {
	class  string // its class, subclass and protocol: "03/01/01"
	driver string // the driver that holds it; "" if none does
}

// interfaces returns the interfaces of the USB device at dir, whose kernel
// name is port, in order.
func (r *reader) interfaces(dir, port string) ([]usbInterface, error) {
	entries, err := fs.ReadDir(r.sys, dir)
	if gone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("devices: list /%s: %w", dir, err)
	}
	var list []usbInterface
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), port+":") {
			continue
		}
		idir := dir + "/" + e.Name()
		var class []string
		for _, name := range []string{"bInterfaceClass", "bInterfaceSubClass", "bInterfaceProtocol"} {
			text, _, err := r.text(idir + "/" + name)
			if err != nil {
				return nil, err
			}
			class = append(class, text)
		}
		driver, _, err := r.linkName(idir + "/driver")
		if err != nil {
			return nil, err
		}
		list = append(list, usbInterface{class: strings.Join(class, "/"), driver: driver})
	}
	return list, nil
}

// nvidia gives each NVIDIA GPU in list its CDI name, from its UUID in
// proc/driver/nvidia/gpus, and adds those that list lacks, as a GPU without
// DRM's nodes is.
func (r *reader) nvidia(list []Device) ([]Device, error) {
	const gpus = "proc/driver/nvidia/gpus"
	entries, err := fs.ReadDir(r.sys, gpus)
	if gone(err) {
		return list, nil
	}
	if err != nil {
		return nil, fmt.Errorf("devices: list /%s: %w", gpus, err)
	}
	for _, e := range entries {
		info, ok, err := r.text(gpus + "/" + e.Name() + "/information")
		if err != nil {
			return nil, err
		}
		uuid := gpuUUID(info)
		if !ok || uuid == "" {
			continue
		}
		dir, ok, err := r.resolve("sys/bus/pci/devices/" + e.Name())
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		at := strings.TrimPrefix(dir, devicesDir+"/")
		i := slices.IndexFunc(list, func(d Device) bool { return d.Path == at })
		if i < 0 {
			d, err := r.hardware(dir)
			if err != nil {
				return nil, err
			}
			d.Kind, d.Name = KindGPU, gpuName(d.Vendor, d.Driver)
			list, i = append(list, d), len(list)
		}
		list[i].CDI = cdiPrefix + uuid
	}
	return list, nil
}

// gpuUUID returns the UUID that NVIDIA's information file gives, "GPU-…";
// "" if it gives none.
func gpuUUID(info string) string {
	for line := range strings.Lines(info) {
		if uuid, ok := strings.CutPrefix(line, "GPU UUID:"); ok {
			return strings.TrimSpace(uuid)
		}
	}
	return ""
}

// text returns the file name holds, less the newline that ends a sysfs
// attribute. ok is false when it is gone.
func (r *reader) text(name string) (text string, ok bool, err error) {
	b, err := fs.ReadFile(r.sys, name)
	if gone(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("devices: read /%s: %w", name, err)
	}
	return strings.TrimSuffix(string(b), "\n"), true, nil
}

// exists says whether there is a file at name.
func (r *reader) exists(name string) (bool, error) {
	_, err := fs.Stat(r.sys, name)
	if gone(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("devices: look at /%s: %w", name, err)
	}
	return true, nil
}

// resolve returns where the link name leads, as a path from the root. ok is
// false when there is no link: it is gone, or name is no link.
func (r *reader) resolve(name string) (target string, ok bool, err error) {
	// Which error ReadLink gives for a file that is no link depends on the
	// file system, so the file's mode says.
	info, err := fs.Lstat(r.sys, name)
	if gone(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("devices: look at /%s: %w", name, err)
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		return "", false, nil
	}
	target, err = fs.ReadLink(r.sys, name)
	if gone(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("devices: read the link /%s: %w", name, err)
	}
	if path.IsAbs(target) {
		target = path.Clean(target[1:])
	} else {
		target = path.Join(path.Dir(name), target)
	}
	if !fs.ValidPath(target) {
		return "", false, fmt.Errorf("devices: the link /%s leads out of /", name)
	}
	return target, true, nil
}

// linkName returns the last element of where the link name leads, such as a
// subsystem's or a driver's name.
func (r *reader) linkName(name string) (string, bool, error) {
	target, ok, err := r.resolve(name)
	if err != nil || !ok {
		return "", false, err
	}
	return path.Base(target), true, nil
}

// gone says whether err is that of a file that isn't there, or of a device
// that went while it was read.
func gone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENODEV)
}

// field returns the value of key in a uevent file's KEY=value lines.
func field(uevent, key string) string {
	for line := range strings.Lines(uevent) {
		if value, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), key+"="); ok {
			return value
		}
	}
	return ""
}

// Printable returns s, text another machine or its hardware gave, without its
// control and format characters, as a right-to-left override, and the space
// around it, so that it shows safely in a terminal.
func Printable(s string) string {
	return strings.TrimSpace(strings.Map(func(c rune) rune {
		if unicode.IsControl(c) || unicode.Is(unicode.Cf, c) {
			return -1
		}
		return c
	}, s))
}

// marked returns s, a serial number, with each control character and each
// byte that isn't UTF-8 made U+FFFD: it is no longer the serial, so no share
// is made by it (serialPattern), and it travels as text.
func marked(s string) string {
	return strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return utf8.RuneError
		}
		return c
	}, s)
}
