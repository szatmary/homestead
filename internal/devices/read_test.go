package devices

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// tree returns a file system rooted at /, made of entries: "path = text" is
// a file, and "path -> target" a symlink. A target is given from the root,
// and made relative to its link, as sysfs makes its links.
func tree(t *testing.T, entries ...string) fstest.MapFS {
	t.Helper()
	fsys := fstest.MapFS{}
	for _, e := range entries {
		if name, target, ok := strings.Cut(e, " -> "); ok {
			up := strings.Repeat("../", strings.Count(name, "/"))
			fsys[name] = &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte(up + target)}
			continue
		}
		name, text, ok := strings.Cut(e, " = ")
		if !ok {
			t.Fatalf("tree: %q is neither a file nor a link", e)
		}
		fsys[name] = &fstest.MapFile{Data: []byte(text)}
	}
	return fsys
}

// devNode gives the entries of a device node whose directory is dir, under
// sys/devices: its link in sys/dev/<class>, its uevent, which names devname
// and devtype (none if ""), its subsystem link, and its device link to
// device, under sys/devices, unless device is "".
func devNode(class, dir, devname, devtype, subsystem, device string) []string {
	d := "sys/devices/" + dir
	uevent := "MAJOR=1\nMINOR=1\nDEVNAME=" + devname + "\n"
	if devtype != "" {
		uevent += "DEVTYPE=" + devtype + "\n"
	}
	e := []string{
		"sys/dev/" + class + "/" + strings.ReplaceAll(devname, "/", "!") + " -> " + d,
		d + "/uevent = " + uevent,
		d + "/subsystem -> sys/class/" + subsystem,
	}
	if device != "" {
		e = append(e, d+"/device -> sys/devices/"+device)
	}
	return e
}

// char gives the entries of a character device (devNode).
func char(dir, devname, subsystem, device string) []string {
	return devNode("char", dir, devname, "", subsystem, device)
}

// block gives the entries of a block device (devNode).
func block(dir, devname, devtype, device string) []string {
	return devNode("block", dir, devname, devtype, "block", device)
}

// attr gives the entry of a file in the directory dir, under sys/devices.
func attr(dir, name, text string) string {
	return "sys/devices/" + dir + "/" + name + " = " + text + "\n"
}

// driver gives the entry of the driver link of dir, under sys/devices.
func driver(dir, name string) string {
	return "sys/devices/" + dir + "/driver -> sys/bus/any/drivers/" + name
}

// pci gives the entries of the PCI device at dir, under sys/devices, with its
// IDs and driver.
func pci(dir, vendor, product, drv string) []string {
	return []string{
		"sys/devices/" + dir + "/subsystem -> sys/bus/pci",
		attr(dir, "vendor", "0x"+vendor),
		attr(dir, "device", "0x"+product),
		driver(dir, drv),
	}
}

// usbDevice gives the entries of the USB device at dir, under sys/devices:
// its bus node bus/usb/<bus>/<num>, its IDs, its serial (none if ""), its
// product string, its device class, and its interfaces, each
// "<config.n> <class>/<subclass>/<protocol> <driver>", with "-" for no
// driver.
func usbDevice(dir, bus, num, vendor, product, serial, name, class string, interfaces ...string) []string {
	e := char(dir, "bus/usb/"+bus+"/"+num, "usb", "")
	e = append(e,
		attr(dir, "idVendor", vendor),
		attr(dir, "idProduct", product),
		attr(dir, "busnum", strings.TrimLeft(bus, "0")),
		attr(dir, "product", name),
		attr(dir, "bDeviceClass", class),
	)
	if serial != "" {
		e = append(e, attr(dir, "serial", serial))
	}
	for _, i := range interfaces {
		var n, classes, drv string
		fmt.Sscan(i, &n, &classes, &drv)
		c := strings.Split(classes, "/")
		dir := dir + "/" + path.Base(dir) + ":" + n
		e = append(e,
			attr(dir, "bInterfaceClass", c[0]),
			attr(dir, "bInterfaceSubClass", c[1]),
			attr(dir, "bInterfaceProtocol", c[2]),
		)
		if drv != "-" {
			e = append(e, driver(dir, drv))
		}
	}
	return e
}

// read is Read of the tree of entries, which must not fail.
func read(t *testing.T, entries ...[]string) []Device {
	t.Helper()
	fsys := tree(t, slices.Concat(entries...)...)
	got, err := Read(fsys)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	onDisk, err := Read(written(t, fsys))
	if err != nil {
		t.Fatalf("Read, through os.DirFS: %v", err)
	}
	if !reflect.DeepEqual(onDisk, got) {
		t.Fatalf("Read gave\n%+v\nin memory, and\n%+v\nthrough os.DirFS", got, onDisk)
	}
	return got
}

// written writes fsys to a temporary directory, its links as symlinks, and
// returns the directory through os.DirFS, as a node reads its own root.
func written(t *testing.T, fsys fstest.MapFS) fs.FS {
	t.Helper()
	root := t.TempDir()
	for name, f := range fsys {
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		var err error
		if f.Mode&fs.ModeSymlink != 0 {
			err = os.Symlink(string(f.Data), file)
		} else {
			err = os.WriteFile(file, f.Data, 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return os.DirFS(root)
}

// wantDevices fails t unless got is want.
func wantDevices(t *testing.T, got, want []Device) {
	t.Helper()
	if reflect.DeepEqual(got, want) {
		return
	}
	t.Errorf("Read gave %d devices, want %d", len(got), len(want))
	for i := range max(len(got), len(want)) {
		var g, w Device
		if i < len(got) {
			g = got[i]
		}
		if i < len(want) {
			w = want[i]
		}
		if !reflect.DeepEqual(g, w) {
			t.Errorf("device %d:\n got  %+v\n want %+v", i, g, w)
		}
	}
}

func TestReadPi(t *testing.T) {
	const (
		codec = "platform/soc/3f00b840.mailbox/bcm2835-codec"
		v3d   = "platform/v3dbus/fec00000.v3d"
		vc4   = "platform/gpu"
		card  = "platform/emmc2bus/fe340000.mmc/mmc_host/mmc0/mmc0:aaaa"
	)
	got := read(t,
		char("platform/soc/3f200000.gpio/gpiochip0", "gpiochip0", "gpio", ""),
		char(codec+"/video4linux/video10", "video10", "video4linux", codec),
		char(codec+"/video4linux/video11", "video11", "video4linux", codec),
		char(codec+"/video4linux/video12", "video12", "video4linux", codec),
		[]string{driver(codec, "bcm2835-codec")},
		char(v3d+"/drm/card0", "dri/card0", "drm", v3d),
		char(v3d+"/drm/renderD128", "dri/renderD128", "drm", v3d),
		[]string{driver(v3d, "v3d")},
		char(vc4+"/drm/card1", "dri/card1", "drm", vc4),
		[]string{driver(vc4, "vc4-drm")},
		block(card+"/block/mmcblk0", "mmcblk0", "disk", card),
		block(card+"/block/mmcblk0/mmcblk0p1", "mmcblk0p1", "partition", ""),
		[]string{driver(card, "mmcblk")},
		char("virtual/dma_heap/linux,cma", "dma_heap/linux,cma", "dma_heap", ""),
		char("virtual/misc/kvm", "kvm", "misc", ""),
		char("virtual/misc/fuse", "fuse", "misc", ""),
		char("virtual/tty/tty1", "tty1", "tty", ""),
	)
	wantDevices(t, got, []Device{
		{Kind: KindOther, Name: "mmc0:aaaa", Path: card, Driver: "mmcblk", Refused: "a disk", Withheld: []Node{{"/dev/mmcblk0", "block"}}},
		{Kind: KindGPU, Name: "vc4-drm GPU", Path: vc4, Driver: "vc4-drm", Refused: "no render node"},
		{Kind: KindVideo, Name: "bcm2835-codec", Path: codec, Driver: "bcm2835-codec", Nodes: []Node{
			{"/dev/video10", "video4linux"}, {"/dev/video11", "video4linux"}, {"/dev/video12", "video4linux"},
		}},
		{Kind: KindGPIO, Name: "gpiochip0", Path: "platform/soc/3f200000.gpio/gpiochip0", Nodes: []Node{{"/dev/gpiochip0", "gpio"}}},
		{Kind: KindGPU, Name: "v3d GPU", Path: v3d, Driver: "v3d", Nodes: []Node{{"/dev/dri/renderD128", "drm"}}},
		{Kind: KindDMAHeap, Name: "linux,cma", Path: "virtual/dma_heap/linux,cma", Nodes: []Node{{"/dev/dma_heap/linux,cma", "dma_heap"}}},
		{Kind: KindKVM, Name: "kvm", Path: "virtual/misc/kvm", Nodes: []Node{{"/dev/kvm", "misc"}}},
	})
	for _, d := range got {
		if d.Kind == KindGPIO && !d.Kind.Many() {
			t.Error("a GPIO chip is not Many")
		}
	}
}

// Of a PC's 32 ttyS ports, only those that are real are listed, and the
// console can't be shared.
func TestReadSkipsPlaceholderPorts(t *testing.T) {
	entries := [][]string{
		char("pnp0/00:05/tty/ttyS0", "ttyS0", "tty", "pnp0/00:05"),
		{attr("pnp0/00:05/tty/ttyS0", "type", "4"), driver("pnp0/00:05", "serial")},
		{driver("platform/serial8250", "serial8250")},
		{"sys/class/tty/console -> sys/devices/virtual/tty/console", attr("virtual/tty/console", "active", "tty0 ttyS1")},
	}
	for i := 1; i < 32; i++ {
		dir := fmt.Sprintf("platform/serial8250/tty/ttyS%d", i)
		typ := "0"
		if i == 1 {
			typ = "4"
		}
		entries = append(entries, char(dir, fmt.Sprintf("ttyS%d", i), "tty", "platform/serial8250"), []string{attr(dir, "type", typ)})
	}
	wantDevices(t, read(t, entries...), []Device{
		{Kind: KindSerial, Name: "serial8250", Path: "platform/serial8250", Driver: "serial8250", Refused: "this machine's console", Withheld: []Node{{"/dev/ttyS1", "tty"}}},
		{Kind: KindSerial, Name: "00:05", Path: "pnp0/00:05", Driver: "serial", Nodes: []Node{{"/dev/ttyS0", "tty"}}},
	})
}

func TestReadIntelGPU(t *testing.T) {
	const gpu = "pci0000:00/0000:00:02.0"
	for _, drv := range []string{"i915", "xe"} {
		t.Run(drv, func(t *testing.T) {
			got := read(t,
				pci(gpu, "8086", "3184", drv),
				char(gpu+"/drm/card0", "dri/card0", "drm", gpu),
				char(gpu+"/drm/renderD128", "dri/renderD128", "drm", gpu),
			)
			wantDevices(t, got, []Device{{
				Kind: KindGPU, Name: "Intel GPU", Path: gpu, Vendor: "8086", Product: "3184", Driver: drv,
				Nodes: []Node{{"/dev/dri/renderD128", "drm"}},
			}})
		})
	}
}

// An AMD GPU gives its render node, then /dev/kfd, which ROCm needs.
func TestReadAMDGPU(t *testing.T) {
	const gpu = "pci0000:00/0000:00:01.1/0000:03:00.0"
	got := read(t,
		pci(gpu, "1002", "744c", "amdgpu"),
		char(gpu+"/drm/card0", "dri/card0", "drm", gpu),
		char(gpu+"/drm/renderD128", "dri/renderD128", "drm", gpu),
		char("virtual/kfd/kfd", "kfd", "kfd", ""),
		[]string{"sys/class/kfd/kfd -> sys/devices/virtual/kfd/kfd"},
	)
	wantDevices(t, got, []Device{{
		Kind: KindGPU, Name: "AMD GPU", Path: gpu, Vendor: "1002", Product: "744c", Driver: "amdgpu",
		Nodes: []Node{{"/dev/dri/renderD128", "drm"}, {"/dev/kfd", "kfd"}},
	}})
}

// An NVIDIA GPU is given through its CDI name, by its UUID, with or without
// DRM's nodes.
func TestReadNvidiaGPU(t *testing.T) {
	const (
		gpu  = "pci0000:00/0000:00:01.0/0000:01:00.0"
		uuid = "GPU-0a1b2c3d-4e5f-6a7b-8c9d-0e1f2a3b4c5d"
	)
	nvidia := slices.Concat(pci(gpu, "10de", "2e12", "nvidia"), []string{
		"sys/bus/pci/devices/0000:01:00.0 -> sys/devices/" + gpu,
		"proc/driver/nvidia/gpus/0000:01:00.0/information = Model: \t\t NVIDIA GB10\nIRQ:   \t\t 140\nGPU UUID: \t " + uuid + "\nBus Location: \t 0000:01:00.0\n",
	})
	t.Run("with DRM", func(t *testing.T) {
		got := read(t, nvidia,
			char(gpu+"/drm/card1", "dri/card1", "drm", gpu),
			char(gpu+"/drm/renderD128", "dri/renderD128", "drm", gpu),
		)
		wantDevices(t, got, []Device{{
			Kind: KindGPU, Name: "NVIDIA GPU", Path: gpu, Vendor: "10de", Product: "2e12", Driver: "nvidia",
			Nodes: []Node{{"/dev/dri/renderD128", "drm"}}, CDI: "nvidia.com/gpu=" + uuid,
		}})
	})
	t.Run("without DRM", func(t *testing.T) {
		wantDevices(t, read(t, nvidia), []Device{{
			Kind: KindGPU, Name: "NVIDIA GPU", Path: gpu, Vendor: "10de", Product: "2e12", Driver: "nvidia",
			CDI: "nvidia.com/gpu=" + uuid,
		}})
	})
}

func TestReadUSB(t *testing.T) {
	const (
		hub      = "platform/soc/3f980000.usb/usb1"
		uart     = hub + "/1-1/1-1.1"
		sdr      = hub + "/1-1/1-1.2"
		tuner    = hub + "/1-1/1-1.3"
		keyboard = hub + "/1-1/1-1.4"
		ups      = hub + "/1-1/1-1.5"
		stick    = hub + "/1-1/1-1.6"
		scsi     = stick + "/1-1.6:1.0/host0/target0:0:0/0:0:0:0"
	)
	got := read(t,
		usbDevice(hub, "001", "001", "1d6b", "0002", "3f980000.usb", "DWC OTG Controller", "09", "1.0 09/00/00 hub"),
		usbDevice(hub+"/1-1", "001", "002", "0424", "9514", "", "USB hub", "09", "1.0 09/00/02 hub"),
		usbDevice(uart, "001", "003", "10c4", "ea60", "0001", "CP2102 USB to UART Bridge Controller", "00", "1.0 ff/00/00 cp210x"),
		char(uart+"/1-1.1:1.0/ttyUSB0/tty/ttyUSB0", "ttyUSB0", "tty", uart+"/1-1.1:1.0/ttyUSB0"),
		usbDevice(sdr, "001", "004", "0bda", "2838", "00000001", "RTL2838UHIDIR", "00", "1.0 ff/ff/ff -", "1.1 ff/ff/ff -"),
		usbDevice(tuner, "001", "005", "2040", "8268", "0011223344", "WinTV", "00", "1.0 ff/00/00 em28xx"),
		char(tuner+"/1-1.3:1.0/dvb/dvb0.frontend0", "dvb/adapter0/frontend0", "dvb", tuner+"/1-1.3:1.0"),
		char(tuner+"/1-1.3:1.0/dvb/dvb0.demux0", "dvb/adapter0/demux0", "dvb", tuner+"/1-1.3:1.0"),
		char(tuner+"/1-1.3:1.0/dvb/dvb0.dvr0", "dvb/adapter0/dvr0", "dvb", tuner+"/1-1.3:1.0"),
		usbDevice(keyboard, "001", "006", "046d", "c31c", "", "USB Keyboard", "00", "1.0 03/01/01 usbhid", "1.1 03/00/00 usbhid"),
		char(keyboard+"/1-1.4:1.0/0003:046D:C31C.0001/input/input5/event5", "input/event5", "input", keyboard+"/1-1.4:1.0/0003:046D:C31C.0001/input/input5"),
		usbDevice(ups, "001", "007", "0764", "0501", "", "\x1b[2JUPS", "00", "1.0 03/00/00 usbhid"),
		char(ups+"/1-1.5:1.0/usbmisc/hiddev0", "usb/hiddev0", "usbmisc", ups+"/1-1.5:1.0"),
		char(ups+"/1-1.5:1.0/0003:0764:0501.0002/hidraw/hidraw0", "hidraw0", "hidraw", ups+"/1-1.5:1.0/0003:0764:0501.0002"),
		usbDevice(stick, "001", "008", "0781", "5583", "4C530001", "Ultra Fit", "00", "1.0 08/06/50 usb-storage"),
		block(scsi+"/block/sda", "sda", "disk", scsi),
		char(scsi+"/scsi_generic/sg0", "sg0", "scsi_generic", scsi),
		[]string{attr(scsi, "type", "0")},
	)
	wantDevices(t, got, []Device{
		{Kind: KindUSB, Name: "CP2102 USB to UART Bridge Controller", Path: uart, Vendor: "10c4", Product: "ea60", Serial: "0001", Port: "1-1.1", Driver: "cp210x",
			Nodes: []Node{{"/dev/bus/usb/001/003", "usb"}, {"/dev/ttyUSB0", "tty"}}},
		{Kind: KindUSB, Name: "RTL2838UHIDIR", Path: sdr, Vendor: "0bda", Product: "2838", Serial: "00000001", Port: "1-1.2",
			Nodes: []Node{{"/dev/bus/usb/001/004", "usb"}}},
		{Kind: KindUSB, Name: "WinTV", Path: tuner, Vendor: "2040", Product: "8268", Serial: "0011223344", Port: "1-1.3", Driver: "em28xx",
			Nodes: []Node{{"/dev/bus/usb/001/005", "usb"}, {"/dev/dvb/adapter0/demux0", "dvb"}, {"/dev/dvb/adapter0/dvr0", "dvb"}, {"/dev/dvb/adapter0/frontend0", "dvb"}}},
		{Kind: KindUSB, Name: "USB Keyboard", Path: keyboard, Vendor: "046d", Product: "c31c", Port: "1-1.4", Driver: "usbhid", Refused: "a keyboard or mouse",
			Withheld: []Node{{"/dev/bus/usb/001/006", "usb"}, {"/dev/input/event5", "input"}}},
		{Kind: KindUSB, Name: "[2JUPS", Path: ups, Vendor: "0764", Product: "0501", Port: "1-1.5", Driver: "usbhid",
			Nodes: []Node{{"/dev/bus/usb/001/007", "usb"}}},
		// Its bus node would reach the disk past its driver.
		{Kind: KindUSB, Name: "Ultra Fit", Path: stick, Vendor: "0781", Product: "5583", Serial: "4C530001", Port: "1-1.6", Driver: "usb-storage", Refused: "a disk",
			Withheld: []Node{{"/dev/bus/usb/001/008", "usb"}, {"/dev/sda", "block"}, {"/dev/sg0", "scsi_generic"}}},
	})
}

// An optical drive is its block node and its SCSI generic node; a disk's
// SCSI generic node is a disk.
func TestReadOptical(t *testing.T) {
	const (
		drive = "pci0000:00/0000:00:17.0/ata2/host1/target1:0:0/1:0:0:0"
		disk  = "pci0000:00/0000:00:17.0/ata1/host0/target0:0:0/0:0:0:0"
	)
	got := read(t,
		[]string{attr(drive, "type", "5"), driver(drive, "sr")},
		block(drive+"/block/sr0", "sr0", "disk", drive),
		char(drive+"/scsi_generic/sg0", "sg0", "scsi_generic", drive),
		char(drive+"/bsg/1:0:0:0", "bsg/1:0:0:0", "bsg", drive),
		[]string{attr(disk, "type", "0"), driver(disk, "sd")},
		block(disk+"/block/sda", "sda", "disk", disk),
		char(disk+"/scsi_generic/sg1", "sg1", "scsi_generic", disk),
	)
	wantDevices(t, got, []Device{
		{Kind: KindOther, Name: "0:0:0:0", Path: disk, Driver: "sd", Refused: "a disk", Withheld: []Node{{"/dev/sda", "block"}, {"/dev/sg1", "scsi_generic"}}},
		{Kind: KindOptical, Name: "1:0:0:0", Path: drive, Driver: "sr", Nodes: []Node{{"/dev/sg0", "scsi_generic"}, {"/dev/sr0", "block"}}},
	})
}

// A USB optical drive gives its bus node, its optical block node and its SCSI
// generic node, and a USB adapter its GPIO, I2C and SPI nodes: Lines gives
// each, and a rule matches each, by the device's identity. A USB stick stays
// refused (TestReadUSB).
func TestReadUSBOpticalAndAdapter(t *testing.T) {
	const (
		hub     = "platform/soc/3f980000.usb/usb1/1-1"
		drive   = hub + "/1-1.2"
		scsi    = drive + "/1-1.2:1.0/host0/target0:0:0/0:0:0:0"
		adapter = hub + "/1-1.3"
		iface   = adapter + "/1-1.3:1.0"
	)
	got := read(t,
		usbDevice(drive, "001", "004", "0e8d", "1887", "R8RE6GDC10022U", "MT1887", "00", "1.0 08/06/50 usb-storage"),
		block(scsi+"/block/sr0", "sr0", "disk", scsi),
		char(scsi+"/scsi_generic/sg0", "sg0", "scsi_generic", scsi),
		char(scsi+"/bsg/0:0:0:0", "bsg/0:0:0:0", "bsg", scsi),
		[]string{attr(scsi, "type", "5")},
		usbDevice(adapter, "001", "005", "1a86", "5512", "", "CH341", "ff", "1.0 ff/01/02 ch341"),
		char(iface+"/gpiochip2", "gpiochip2", "gpio", iface),
		char(iface+"/i2c-3/i2c-dev/i2c-3", "i2c-3", "i2c-dev", iface+"/i2c-3"),
		char(iface+"/spi_master/spi1/spi1.0/spidev/spidev1.0", "spidev1.0", "spidev", iface+"/spi_master/spi1/spi1.0"),
	)
	dvd := Device{Kind: KindUSB, Name: "MT1887", Path: drive, Vendor: "0e8d", Product: "1887", Serial: "R8RE6GDC10022U", Port: "1-1.2", Driver: "usb-storage",
		Nodes: []Node{{"/dev/bus/usb/001/004", "usb"}, {"/dev/sg0", "scsi_generic"}, {"/dev/sr0", "block"}}}
	ch341 := Device{Kind: KindUSB, Name: "CH341", Path: adapter, Vendor: "1a86", Product: "5512", Port: "1-1.3", Driver: "ch341",
		Nodes: []Node{{"/dev/bus/usb/001/005", "usb"}, {"/dev/gpiochip2", "gpio"}, {"/dev/i2c-3", "i2c-dev"}, {"/dev/spidev1.0", "spidev"}}}
	wantDevices(t, got, []Device{dvd, ch341})

	here := []Listing{{Node: nodeA, Connected: true, Devices: got}}
	shares := []Share{NewShare("dvd", nodeA, dvd, here), NewShare("bus", nodeA, ch341, here)}
	for i, want := range [][]string{
		{"/dev/bus/usb/001/004", "/dev/sg0", "/dev/sr0"},
		{"/dev/bus/usb/001/005", "/dev/gpiochip2", "/dev/i2c-3", "/dev/spidev1.0"},
	} {
		if lines := Lines(shares[i], got[i]); !slices.Equal(lines, want) {
			t.Errorf("Lines of %s = %q, want %q", shares[i].Name, lines, want)
		}
	}
	const (
		start = `ACTION!="remove", ENV{DEVNAME}=="?*", `
		run   = `, RUN+="/usr/bin/setfacl -m g:homestead-devices:rw $devnode"`
		usb   = `SUBSYSTEM=="usb|tty|video4linux|sound|dvb|gpio|i2c-dev|spidev", `
		bus   = `KERNELS=="1-1.3", ATTRS{idVendor}=="1a86", ATTRS{idProduct}=="5512"`
		disc  = `ATTRS{idVendor}=="0e8d", ATTRS{idProduct}=="1887", ATTRS{serial}=="R8RE6GDC10022U"`
	)
	want := wantHeader +
		"\n# bus\n" + start + usb + bus + run + "\n" +
		"\n# dvd\n" + start + usb + disc + run + "\n" +
		start + `SUBSYSTEM=="block", KERNEL=="sr*", ` + disc + run + "\n" +
		start + `SUBSYSTEM=="scsi_generic", ATTR{device/type}=="5", ` + disc + run + "\n"
	if rules := string(PlanFix(shares, got, noACLs(), nil).Rules); rules != want {
		t.Errorf("the rules are\n%s\nwant\n%s", rules, want)
	}
}

func TestReadAccelAndOther(t *testing.T) {
	const (
		npu   = "pci0000:00/0000:00:0b.0"
		hailo = "pci0000:00/0000:00:1c.0/0000:02:00.0"
	)
	got := read(t,
		pci(npu, "8086", "7d1d", "intel_vpu"),
		char(npu+"/accel/accel0", "accel/accel0", "accel", npu),
		pci(hailo, "1e60", "2864", "hailo"),
		char(hailo+"/hailo_chardev/hailo0", "hailo0", "hailo_chardev", hailo),
	)
	wantDevices(t, got, []Device{
		{Kind: KindAccelerator, Name: "0000:00:0b.0", Path: npu, Vendor: "8086", Product: "7d1d", Driver: "intel_vpu", Nodes: []Node{{"/dev/accel/accel0", "accel"}}},
		{Kind: KindOther, Name: "0000:02:00.0", Path: hailo, Vendor: "1e60", Product: "2864", Driver: "hailo", Nodes: []Node{{"/dev/hailo0", "hailo_chardev"}}},
	})
	if !got[0].Kind.Many() || got[1].Kind.Many() {
		t.Error("an accelerator is not Many, or another device is")
	}
}

// Each device that amounts to control of the host is listed, can't be
// shared, and gives a container no node: its nodes are withheld.
func TestReadRefused(t *testing.T) {
	// A Raspberry Pi's firmware mailbox, and its key services.
	const vcio = "platform/soc/soc:firmware/soc:firmware:vcio"
	firmware := func(names ...string) []string {
		var e []string
		for _, name := range names {
			e = append(e, char(vcio+"/misc/"+name, name, "misc", vcio)...)
		}
		return e
	}
	for _, tc := range []struct {
		name    string
		entries []string
		want    string
	}{
		{"watchdog0", char("platform/bcm2835-wdt/watchdog/watchdog0", "watchdog0", "watchdog", "platform/bcm2835-wdt"), "it can restart this machine"},
		{"misc watchdog", char("platform/bcm2835-wdt/misc/watchdog", "watchdog", "misc", "platform/bcm2835-wdt"), "it can restart this machine"},
		{"rtc0", char("pnp0/00:02/rtc/rtc0", "rtc0", "rtc", "pnp0/00:02"), "it sets the clock"},
		{"tpm0", char("pnp0/00:06/tpm/tpm0", "tpm0", "tpm", "pnp0/00:06"), "it holds this machine's keys"},
		{"tpmrm0", char("pnp0/00:06/tpmrm/tpmrm0", "tpmrm0", "tpmrm", "pnp0/00:06"), "it holds this machine's keys"},
		{"mei0", char("pci0000:00/0000:00:16.0/mei/mei0", "mei0", "mei", "pci0000:00/0000:00:16.0"), "it controls this machine's power"},
		{"ipmi0", char("platform/ipmi_si.0/ipmi/ipmi0", "ipmi0", "ipmi", "platform/ipmi_si.0"), "it controls this machine's power"},
		{"mtd0", char("platform/soc/spi0/spi0.0/mtd/mtd0", "mtd0", "mtd", "platform/soc/spi0/spi0.0"), "a write can stop this machine booting"},
		{"a vfio group", char("pci0000:00/0000:00:1f.3/vfio/12", "vfio/12", "vfio", "pci0000:00/0000:00:1f.3"), "it hands over a whole PCI device"},
		{"a vfio device", char("pci0000:00/0000:00:1f.3/vfio-dev/vfio0", "vfio/devices/vfio0", "vfio-dev", "pci0000:00/0000:00:1f.3"), "it hands over a whole PCI device"},
		{"nvme0", char("pci0000:00/0000:00:1d.0/0000:01:00.0/nvme/nvme0", "nvme0", "nvme", "pci0000:00/0000:00:1d.0/0000:01:00.0"), "a disk"},
		{"input/event3", char("platform/i8042/serio0/input/input3/event3", "input/event3", "input", "platform/i8042/serio0/input/input3"), "a keyboard or mouse"},
		{"vcio", firmware("vcio"), "a write can stop this machine booting"},
		{"vcio_crypto", firmware("vcio_crypto"), "it holds this machine's keys"},
		{"vcio_provisioning", firmware("vcio_provisioning"), "it holds this machine's keys"},
		{"the firmware's nodes", firmware("vcio", "vcio_ab", "vcio_crypto", "vcio_gencmd", "vcio_provisioning"), "a write can stop this machine booting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := read(t, tc.entries)
			if len(got) != 1 || got[0].Refused != tc.want || got[0].Nodes != nil || got[0].Withheld == nil {
				t.Errorf("Read = %+v, want one device refused %q, with no node, its nodes withheld", got, tc.want)
			}
		})
	}
}

// A name from the hardware loses its control and format characters, as a
// right-to-left override, and the space around it, so that it shows safely
// at root's prompt.
func TestPrintable(t *testing.T) {
	for in, want := range map[string]string{
		" \x1b[2JUPS\t":         "[2JUPS",
		"USB\u202Egnp.exe":      "USBgnp.exe",
		"zero\u200Bwidth\uFEFF": "zerowidth",
		"Ultra Fit":             "Ultra Fit",
	} {
		if got := printable(in); got != want {
			t.Errorf("printable(%q) = %q, want %q", in, got, want)
		}
	}
}

// An entry whose device goes as it is read is left out; the rest are listed.
func TestReadSkipsVanished(t *testing.T) {
	got := read(t,
		[]string{"sys/dev/char/189:9 -> sys/devices/platform/soc/3f980000.usb/usb1/1-1/1-1.9"},
		char("platform/soc/3f200000.gpio/gpiochip0", "gpiochip0", "gpio", ""),
	)
	if len(got) != 1 || got[0].Name != "gpiochip0" {
		t.Errorf("Read = %+v, want gpiochip0 alone", got)
	}
}

// A node whose name holds ':', as an IIO sensor's /dev/iio:device0, is never
// given, as AddDevice= can't take its name: a device with no other node isn't
// listed.
func TestReadDropsNamesWithColons(t *testing.T) {
	const adc = "platform/soc/3f804000.i2c/i2c-1/1-0048"
	got := read(t,
		char(adc+"/iio:device0", "iio:device0", "iio", adc),
		[]string{driver(adc, "ads1015")},
		char("platform/soc/3f200000.gpio/gpiochip0", "gpiochip0", "gpio", ""),
	)
	wantDevices(t, got, []Device{{Kind: KindGPIO, Name: "gpiochip0", Path: "platform/soc/3f200000.gpio/gpiochip0", Nodes: []Node{{"/dev/gpiochip0", "gpio"}}}})
}

// A file where sysfs has a link, as a device link or a driver link, is no
// link: the node is listed, on any file system.
func TestReadNotALink(t *testing.T) {
	const chip = "platform/soc/3f200000.gpio/gpiochip0"
	got := read(t,
		char(chip, "gpiochip0", "gpio", ""),
		[]string{attr(chip, "device", "not a link"), attr(chip, "driver", "not a link")},
	)
	wantDevices(t, got, []Device{{Kind: KindGPIO, Name: "gpiochip0", Path: chip, Nodes: []Node{{"/dev/gpiochip0", "gpio"}}}})
}

// A machine with no sys/dev/char has no devices to list.
func TestReadNoSysfs(t *testing.T) {
	got, err := Read(fstest.MapFS{})
	if err != nil || got != nil {
		t.Errorf("Read = %v, %v; want none, and no error", got, err)
	}
}
