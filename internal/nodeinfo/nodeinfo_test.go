package nodeinfo

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shirou/gopsutil/v4/disk"

	"github.com/szatmary/homestead/internal/clock"
)

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseNvidiaSMI(t *testing.T) {
	got, err := parseNvidiaSMI(readTestdata(t, "nvidia_smi.csv"))
	if err != nil {
		t.Fatal(err)
	}
	want := GPUUsage{Available: true, Percent: 37, MemUsed: 2048 << 20}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestParseNvidiaSMIUsesFirstGPU(t *testing.T) {
	got, err := parseNvidiaSMI([]byte("5, 10\n90, 20\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Percent != 5 || got.MemUsed != 10<<20 {
		t.Fatalf("got %+v, want first GPU", got)
	}
}

func TestParseNvidiaGarbage(t *testing.T) {
	if _, err := parseNvidiaSMI(readTestdata(t, "nvidia_smi_garbage.txt")); err == nil {
		t.Fatal("expected an error for nvidia-smi failure text")
	}
}

func TestParseIoreg(t *testing.T) {
	got, err := parseIoreg(readTestdata(t, "ioreg_apple.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !got.Available || got.Percent < 0 || got.Percent > 100 {
		t.Fatalf("got %+v, want available with percent in 0..100", got)
	}
	if got.MemUsed != 448610304 {
		t.Fatalf("MemUsed = %d, want 448610304 (the \"In use system memory\" value, not the driver one)", got.MemUsed)
	}
}

func TestParseIoregWithoutStatistics(t *testing.T) {
	if _, err := parseIoreg([]byte("no accelerators here\n")); err == nil {
		t.Fatal("expected an error")
	}
}

func TestParseIoregModel(t *testing.T) {
	if got := parseIoregModel(readTestdata(t, "ioreg_apple.txt")); got != "Apple M4" {
		t.Fatalf("model = %q, want Apple M4", got)
	}
	if got := parseIoregModel([]byte("nothing")); got != "" {
		t.Fatalf("model = %q, want empty", got)
	}
}

func TestParseAMD(t *testing.T) {
	got, err := parseAMD([]byte("42\n"), []byte("1073741824\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := GPUUsage{Available: true, Percent: 42, MemUsed: 1 << 30}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if _, err := parseAMD([]byte("x"), []byte("1")); err == nil {
		t.Fatal("expected an error for a non-numeric busy value")
	}
	if _, err := parseAMD([]byte("1"), []byte("")); err == nil {
		t.Fatal("expected an error for an empty memory value")
	}
}

type failingGPU struct{ calls int }

func (g *failingGPU) Read(context.Context) (GPUUsage, error) {
	g.calls++
	return GPUUsage{}, errors.New("gpu exploded")
}

type fixedGPU struct{ usage GPUUsage }

func (g fixedGPU) Read(context.Context) (GPUUsage, error) { return g.usage, nil }

func TestSamplerSurvivesFailingGPU(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	s := NewSampler(&failingGPU{}, clock.NewFake(time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)), log)

	for i := range 3 {
		u, err := s.Sample(context.Background())
		if err != nil {
			t.Fatalf("sample %d: %v", i, err)
		}
		if u.GPU.Available || u.GPU.Percent != 0 || u.GPU.MemUsed != 0 {
			t.Fatalf("sample %d: GPU = %+v, want unavailable", i, u.GPU)
		}
		if u.MemUsed == 0 {
			t.Fatalf("sample %d: memory not populated", i)
		}
		if u.CPUPercent < 0 || u.CPUPercent > 100 {
			t.Fatalf("sample %d: CPU percent %v out of range", i, u.CPUPercent)
		}
	}
	if n := bytes.Count(logs.Bytes(), []byte("\n")); n != 1 {
		t.Fatalf("logged %d records, want 1:\n%s", n, logs.String())
	}
	if !bytes.Contains(logs.Bytes(), []byte("gpu exploded")) {
		t.Fatalf("log record does not carry the error:\n%s", logs.String())
	}
}

type flakyGPU struct{ fail bool }

func (g *flakyGPU) Read(context.Context) (GPUUsage, error) {
	if g.fail {
		return GPUUsage{}, errors.New("gpu exploded")
	}
	return GPUUsage{Available: true, Percent: 7}, nil
}

func TestSamplerLogsGPURecovery(t *testing.T) {
	var logs bytes.Buffer
	gpu := &flakyGPU{fail: true}
	s := NewSampler(gpu, clock.NewFake(time.Now()), slog.New(slog.NewTextHandler(&logs, nil)))

	sample := func() Usage {
		u, err := s.Sample(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	sample()
	gpu.fail = false
	u := sample()
	sample()
	if !u.GPU.Available || u.GPU.Percent != 7 {
		t.Fatalf("GPU = %+v, want available at 7%%", u.GPU)
	}
	if n := bytes.Count(logs.Bytes(), []byte("\n")); n != 2 {
		t.Fatalf("logged %d records, want 2 (failure, recovery):\n%s", n, logs.String())
	}
}

func TestSamplerStampsClockAndReportsDisks(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	var logs bytes.Buffer
	s := NewSampler(fixedGPU{GPUUsage{Available: true, Percent: 3}}, clock.NewFake(now), slog.New(slog.NewTextHandler(&logs, nil)))
	u, err := s.Sample(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !u.At.Equal(now) {
		t.Fatalf("At = %v, want %v", u.At, now)
	}
	if len(u.Disks) == 0 {
		t.Fatal("no disks reported")
	}
	for _, d := range u.Disks {
		if d.Total == 0 || d.Used > d.Total {
			t.Fatalf("bad disk %+v", d)
		}
	}
	if logs.Len() != 0 {
		t.Fatalf("unexpected log output: %s", logs.String())
	}
}

func TestHistoryCapsAt720(t *testing.T) {
	h := NewHistory()
	id := uuid.New()
	base := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	for i := range HistoryLen + 5 {
		h.Add(id, Usage{At: base.Add(time.Duration(i) * SampleInterval)})
	}
	got := h.Get(id)
	if len(got) != HistoryLen {
		t.Fatalf("len = %d, want %d", len(got), HistoryLen)
	}
	if !got[0].At.Equal(base.Add(5 * SampleInterval)) {
		t.Fatalf("oldest = %v, want sample 5", got[0].At)
	}
	if !got[HistoryLen-1].At.Equal(base.Add((HistoryLen + 4) * SampleInterval)) {
		t.Fatalf("newest = %v", got[HistoryLen-1].At)
	}
}

func TestHistoryDropsDuplicateTimestamp(t *testing.T) {
	h := NewHistory()
	id := uuid.New()
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	h.Add(id, Usage{At: at, CPUPercent: 1})
	h.Add(id, Usage{At: at, CPUPercent: 2})
	got := h.Get(id)
	if len(got) != 1 || got[0].CPUPercent != 1 {
		t.Fatalf("got %+v, want only the first sample", got)
	}
}

func TestHistoryIsPerNodeAndGetCopies(t *testing.T) {
	h := NewHistory()
	a, b := uuid.New(), uuid.New()
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	h.Add(a, Usage{At: at})
	if got := h.Get(b); len(got) != 0 {
		t.Fatalf("unknown node has history: %+v", got)
	}
	h.Get(a)[0].CPUPercent = 99
	if h.Get(a)[0].CPUPercent != 0 {
		t.Fatal("Get returned the internal slice")
	}
}

func TestReadFactsOnThisMachine(t *testing.T) {
	f, err := ReadFacts()
	if err != nil {
		t.Fatal(err)
	}
	if f.Cores == 0 || f.MemBytes == 0 {
		t.Fatalf("cores=%d mem=%d, want both > 0", f.Cores, f.MemBytes)
	}
	for _, d := range f.Disks {
		if d.Mount == "" || d.TotalBytes == 0 {
			t.Fatalf("bad disk %+v", d)
		}
	}
	if f.Arch != runtime.GOARCH {
		t.Fatalf("arch = %q, want %q", f.Arch, runtime.GOARCH)
	}
	if f.Os != runtime.GOOS || f.OsVersion == "" || len(f.Disks) == 0 {
		t.Fatalf("incomplete facts: %+v", f)
	}
}

func TestDetectGPUReadsOnThisMachine(t *testing.T) {
	u, err := DetectGPU().Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !u.Available && (u.Percent != 0 || u.MemUsed != 0) {
		t.Fatalf("unavailable GPU carries values: %+v", u)
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" && !u.Available {
		t.Fatal("Apple GPU should be available on darwin/arm64")
	}
}

func TestIsReportableDisk(t *testing.T) {
	cases := []struct {
		name string
		p    disk.PartitionStat
		want bool
	}{
		{"ext4 root", disk.PartitionStat{Device: "/dev/sda1", Mountpoint: "/", Fstype: "ext4"}, true},
		{"apfs data", disk.PartitionStat{Device: "/dev/disk3s5", Mountpoint: "/System/Volumes/Data", Fstype: "apfs", Opts: []string{"rw"}}, true},
		{"apfs sealed system snapshot", disk.PartitionStat{Device: "/dev/disk3s1s1", Mountpoint: "/", Fstype: "apfs", Opts: []string{"ro", "journaled"}}, false},
		{"apfs vm volume", disk.PartitionStat{Device: "/dev/disk3s6", Mountpoint: "/System/Volumes/VM", Fstype: "apfs"}, false},
		{"apfs preboot", disk.PartitionStat{Device: "/dev/disk3s2", Mountpoint: "/System/Volumes/Preboot", Fstype: "apfs"}, false},
		{"simulator runtime", disk.PartitionStat{Device: "/dev/disk5s1", Mountpoint: "/Library/Developer/CoreSimulator/Volumes/iOS_1", Fstype: "apfs", Opts: []string{"ro"}}, false},
		{"devfs", disk.PartitionStat{Device: "devfs", Mountpoint: "/dev", Fstype: "devfs"}, false},
		{"autofs", disk.PartitionStat{Device: "map auto_home", Mountpoint: "/home", Fstype: "autofs"}, false},
		{"tmpfs", disk.PartitionStat{Device: "tmpfs", Mountpoint: "/run", Fstype: "tmpfs"}, false},
		{"overlay", disk.PartitionStat{Device: "overlay", Mountpoint: "/", Fstype: "overlay"}, false},
		{"nfs", disk.PartitionStat{Device: "srv:/x", Mountpoint: "/mnt/x", Fstype: "nfs"}, false},
	}
	for _, c := range cases {
		if got := isReportableDisk(c.p); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestParseProcNetRouteDefaultInterface(t *testing.T) {
	route := "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n" +
		"docker0\t000011AC\t00000000\t0001\t0\t0\t0\t0000FFFF\t0\t0\t0\n" +
		"wlan0\t00000000\t0100A8C0\t0003\t0\t0\t600\t00000000\t0\t0\t0\n"
	got, err := parseProcNetRoute([]byte(route))
	if err != nil || got != "wlan0" {
		t.Fatalf("got %q, %v; want wlan0", got, err)
	}
	if _, err := parseProcNetRoute([]byte("Iface\tDestination\tGateway\n" + "eth0\t0000A8C0\t00000000\n")); err == nil {
		t.Fatal("expected an error when there is no default route")
	}
}

func TestParseRouteGetDefault(t *testing.T) {
	out := "   route to: default\ndestination: default\n       mask: default\n    gateway: 192.168.0.1\n  interface: en0\n      flags: <UP,GATEWAY>\n"
	got, err := parseRouteGetDefault([]byte(out))
	if err != nil || got != "en0" {
		t.Fatalf("got %q, %v; want en0", got, err)
	}
	if _, err := parseRouteGetDefault([]byte("route: writing to routing socket: not in table\n")); err == nil {
		t.Fatal("expected an error when there is no default route")
	}
}

func TestPortKindForDevice(t *testing.T) {
	out := "\nHardware Port: Ethernet Adapter (en3)\nDevice: en3\nEthernet Address: 5e:ca\n\n" +
		"Hardware Port: Wi-Fi\nDevice: en0\nEthernet Address: aa:bb\n\n" +
		"Hardware Port: Thunderbolt Bridge\nDevice: bridge0\nEthernet Address: cc\n"
	wireless, err := macDeviceIsWireless([]byte(out), "en0")
	if err != nil || !wireless {
		t.Fatalf("en0: wireless=%v err=%v, want wireless", wireless, err)
	}
	wireless, err = macDeviceIsWireless([]byte(out), "en3")
	if err != nil || wireless {
		t.Fatalf("en3: wireless=%v err=%v, want wired", wireless, err)
	}
	wireless, err = macDeviceIsWireless([]byte("Hardware Port: AirPort\nDevice: en1\n"), "en1")
	if err != nil || !wireless {
		t.Fatalf("AirPort: wireless=%v err=%v, want wireless", wireless, err)
	}
	if _, err := macDeviceIsWireless([]byte(out), "en9"); err == nil {
		t.Fatal("expected an error for a device with no hardware port")
	}
}

func TestPmsetHasBattery(t *testing.T) {
	if !pmsetHasBattery([]byte("Now drawing from 'AC Power'\n -InternalBattery-0 (id=1)\t93%; charging\n")) {
		t.Fatal("battery not detected")
	}
	if pmsetHasBattery([]byte("Now drawing from 'AC Power'\n")) {
		t.Fatal("battery detected on a desktop")
	}
}

func TestPowerSupplyTypeIsBattery(t *testing.T) {
	if !isBatteryType([]byte("Battery\n")) || isBatteryType([]byte("Mains\n")) {
		t.Fatal("power supply type misclassified")
	}
}

func TestDRMModel(t *testing.T) {
	if got := drmModel("0x10de", "0x2684"); got != "PCI 10de:2684" {
		t.Fatalf("got %q", got)
	}
}

func TestParseNvidiaName(t *testing.T) {
	if got := parseNvidiaName([]byte("NVIDIA GeForce RTX 4090\nNVIDIA T4\n")); got != "NVIDIA GeForce RTX 4090" {
		t.Fatalf("got %q", got)
	}
}

func TestParseCPUInfoModel(t *testing.T) {
	pi := "processor\t: 0\nBogoMIPS\t: 108.00\nCPU part\t: 0xd08\n\nHardware\t: BCM2711\nRevision\t: c03112\nSerial\t\t: 10000000abcdef\nModel\t\t: Raspberry Pi 4 Model B Rev 1.2\n"
	if got := parseCPUInfoModel([]byte(pi)); got != "Raspberry Pi 4 Model B Rev 1.2" {
		t.Fatalf("got %q", got)
	}
	if got := parseCPUInfoModel([]byte("processor\t: 0\nmodel name\t: Intel\n")); got != "" {
		t.Fatalf("got %q, want empty when there is no Model line", got)
	}
}
