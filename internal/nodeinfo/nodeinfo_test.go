package nodeinfo

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/google/uuid"
	"github.com/shirou/gopsutil/v4/disk"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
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
	want := GPUReading{GPUUsage: GPUUsage{Available: true, Percent: 37, MemUsed: new(uint64(2048 << 20))}, Celsius: new(61.0)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// A GPU that shares the machine's memory (NVIDIA's GB10, for one) reports
// its memory used as [N/A]: its reading keeps its use, with no memory figure.
func TestParseNvidiaSMISharedMemory(t *testing.T) {
	got, err := parseNvidiaSMI([]byte("96, [N/A], 38\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := (GPUReading{GPUUsage: GPUUsage{Available: true, Percent: 96}, Celsius: new(38.0)}); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if _, err := parseNvidiaSMI([]byte("[N/A], 10, 38\n")); err == nil {
		t.Fatal("a GPU whose use is not available read without an error")
	}
	// Only nvidia-smi's own marker means no figure: other text is an error.
	if _, err := parseNvidiaSMI([]byte("96, [Not Supported], 38\n")); err == nil {
		t.Fatal("memory used of [Not Supported] read without an error")
	}
	// A GPU whose memory is all free has a figure of zero, not none.
	got, err = parseNvidiaSMI([]byte("0, 0, [N/A]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got.MemUsed == nil || *got.MemUsed != 0 {
		t.Fatalf("memory used of 0 MiB = %v, want a figure of 0", got.MemUsed)
	}
	if got.Celsius != nil {
		t.Fatalf("temperature of [N/A] = %v, want none", *got.Celsius)
	}
}

// A temperature that nvidia-smi words in a way of its own is lost alone, and
// the reading says why.
func TestParseNvidiaSMIUnexpectedTemperature(t *testing.T) {
	got, err := parseNvidiaSMI([]byte("37, 2048, [Unknown Error]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := (GPUUsage{Available: true, Percent: 37, MemUsed: new(uint64(2048 << 20))}); !reflect.DeepEqual(got.GPUUsage, want) {
		t.Errorf("use and memory = %+v, want %+v", got.GPUUsage, want)
	}
	if got.Celsius != nil || got.CelsiusErr == nil || !strings.Contains(got.CelsiusErr.Error(), "[Unknown Error]") {
		t.Errorf("temperature = %v, %v; want none, and an error with its text", got.Celsius, got.CelsiusErr)
	}
}

func TestParseNvidiaSMIUsesFirstGPU(t *testing.T) {
	got, err := parseNvidiaSMI([]byte("5, 10, 40\n90, 20, 80\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Percent != 5 || got.MemUsed == nil || *got.MemUsed != 10<<20 {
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
	if got.MemUsed == nil || *got.MemUsed != 448610304 {
		t.Fatalf("MemUsed = %v, want 448610304 (the \"In use system memory\" value, not the driver one)", got.MemUsed)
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
	want := GPUUsage{Available: true, Percent: 42, MemUsed: new(uint64(1 << 30))}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if _, err := parseAMD([]byte("x"), []byte("1")); err == nil {
		t.Fatal("expected an error for a non-numeric busy value")
	}
	if _, err := parseAMD([]byte("1"), []byte("")); err == nil {
		t.Fatal("expected an error for an empty memory value")
	}
}

type failingGPU struct{}

func (failingGPU) Read(context.Context) (GPUReading, error) {
	return GPUReading{}, errors.New("gpu exploded")
}

type fixedGPU struct{ reading GPUReading }

func (g fixedGPU) Read(context.Context) (GPUReading, error) { return g.reading, nil }

// A GPU that cannot be read never fails a sample: the sample reports it
// unavailable, and says why.
func TestSamplerSurvivesFailingGPU(t *testing.T) {
	s := NewSampler(failingGPU{}, clock.NewFake(time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)))

	for i := range 3 {
		u, unreadable, err := s.Sample(context.Background())
		if err != nil {
			t.Fatalf("sample %d: %v", i, err)
		}
		if u.GPU.Available || u.GPU.Percent != 0 || u.GPU.MemUsed != nil {
			t.Fatalf("sample %d: GPU = %+v, want unavailable", i, u.GPU)
		}
		if unreadable.GPU == nil || unreadable.GPU.Error() != "gpu exploded" {
			t.Fatalf("sample %d: the GPU's failure = %v, want gpu exploded", i, unreadable.GPU)
		}
		if u.MemUsed == 0 {
			t.Fatalf("sample %d: memory not populated", i)
		}
		if u.CPUPercent < 0 || u.CPUPercent > 100 {
			t.Fatalf("sample %d: CPU percent %v out of range", i, u.CPUPercent)
		}
	}
}

type flakyGPU struct{ fail bool }

func (g *flakyGPU) Read(context.Context) (GPUReading, error) {
	if g.fail {
		return GPUReading{}, errors.New("gpu exploded")
	}
	return GPUReading{GPUUsage: GPUUsage{Available: true, Percent: 7}}, nil
}

func TestSamplerReportsGPURecovery(t *testing.T) {
	gpu := &flakyGPU{fail: true}
	s := NewSampler(gpu, clock.NewFake(time.Now()))

	if _, unreadable, err := s.Sample(context.Background()); err != nil || unreadable.GPU == nil {
		t.Fatalf("Sample = %v, %v; want the GPU's failure", unreadable, err)
	}
	gpu.fail = false
	u, unreadable, err := s.Sample(context.Background())
	if err != nil || unreadable.GPU != nil {
		t.Fatalf("Sample = %v, %v; want no failure of the GPU", unreadable, err)
	}
	if !u.GPU.Available || u.GPU.Percent != 7 {
		t.Fatalf("GPU = %+v, want available at 7%%", u.GPU)
	}
}

// TestSamplerStampsClock runs on any machine, with or without a reportable
// disk; measureDisks is tested on fixed partitions below.
func TestSamplerStampsClock(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	s := NewSampler(fixedGPU{GPUReading{GPUUsage: GPUUsage{Available: true, Percent: 3}}}, clock.NewFake(now))
	u, unreadable, err := s.Sample(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !u.At.Equal(now) {
		t.Fatalf("At = %v, want %v", u.At, now)
	}
	for _, d := range u.Disks {
		if _, failed := unreadable.Disks[d.Mount]; failed == d.Available {
			t.Fatalf("disk %+v, whose failure the sample reports as %v", d, unreadable.Disks[d.Mount])
		}
		if d.Available && (d.Total == 0 || d.Used > d.Total) {
			t.Fatalf("bad disk %+v", d)
		}
	}
}

func TestHistoryCapsAt720(t *testing.T) {
	h := NewHistory()
	id := uuid.New()
	base := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	for i := range historyLen + 5 {
		h.Add(id, Sample{Usage: Usage{At: base.Add(time.Duration(i) * SampleInterval)}})
	}
	got := h.Get(id)
	if len(got) != historyLen {
		t.Fatalf("len = %d, want %d", len(got), historyLen)
	}
	if !got[0].At.Equal(base.Add(5 * SampleInterval)) {
		t.Fatalf("oldest = %v, want sample 5", got[0].At)
	}
	if !got[historyLen-1].At.Equal(base.Add((historyLen + 4) * SampleInterval)) {
		t.Fatalf("newest = %v", got[historyLen-1].At)
	}
}

func TestHistoryDropsDuplicateTimestamp(t *testing.T) {
	h := NewHistory()
	id := uuid.New()
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	h.Add(id, Sample{Usage: Usage{At: at, CPUPercent: 1}})
	h.Add(id, Sample{Usage: Usage{At: at, CPUPercent: 2}})
	got := h.Get(id)
	if len(got) != 1 || got[0].CPUPercent != 1 {
		t.Fatalf("got %+v, want only the first sample", got)
	}
}

// A sample older than the newest, as when a heartbeat's reply and an inbound
// heartbeat arrive out of order, is dropped: the history stays in order, and
// Latest never goes backwards.
func TestHistoryDropsAnOlderSample(t *testing.T) {
	h := NewHistory()
	id := uuid.New()
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	h.Add(id, Sample{Usage: Usage{At: at.Add(SampleInterval), CPUPercent: 2}})
	h.Add(id, Sample{Usage: Usage{At: at, CPUPercent: 1}})
	if got := h.Get(id); len(got) != 1 || got[0].CPUPercent != 2 {
		t.Fatalf("got %+v, want only the newer sample", got)
	}
	if got, _ := h.Latest(id); got.CPUPercent != 2 {
		t.Fatalf("Latest = %+v, want the newer sample", got)
	}
}

func TestHistoryAddAtCapacityDoesNotAllocate(t *testing.T) {
	h := NewHistory()
	id := uuid.New()
	base := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	next := 0
	add := func() {
		h.Add(id, Sample{Usage: Usage{At: base.Add(time.Duration(next) * SampleInterval)}})
		next++
	}
	for range historyLen {
		add()
	}

	if allocs := testing.AllocsPerRun(100, add); allocs != 0 {
		t.Fatalf("Add at capacity allocates %v times per call, want 0", allocs)
	}
	if got := h.Get(id); len(got) != historyLen || !got[historyLen-1].At.Equal(base.Add(time.Duration(next-1)*SampleInterval)) {
		t.Fatalf("history has %d samples ending at %v, want %d ending with the last added", len(got), got[len(got)-1].At, historyLen)
	}
}

func TestHistoryGetDoesNotShareDisks(t *testing.T) {
	h := NewHistory()
	id := uuid.New()
	h.Add(id, Sample{Usage: Usage{At: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC), Disks: []DiskUsage{{Mount: "/", Used: 1, Total: 2}}}})

	h.Get(id)[0].Disks[0].Used = 99

	if got := h.Get(id)[0].Disks[0].Used; got != 1 {
		t.Fatalf("stored disk Used = %d after changing a copy, want 1", got)
	}
}

// The details are the latest sample's alone: a sample without a reading that
// the one before it had has none, and a sample that is dropped changes nothing.
func TestHistoryKeepsTheLatestDetails(t *testing.T) {
	h := NewHistory()
	id := uuid.New()
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	details := func(name string) Details {
		return Details{
			MemCache:    new(uint64(5)),
			Sensors:     Sensors{CPUCelsius: new(47.5), FanRPM: []uint32{900}, Drives: []DriveTemperature{{Name: name, Celsius: 30}}},
			Pools:       []Pool{{Name: name, Health: "ONLINE"}},
			DiskDetails: map[string]DiskDetails{"/": {Pool: name}},
		}
	}
	h.Add(id, Sample{Usage{At: at}, details("first")})
	h.Add(id, Sample{Usage{At: at.Add(SampleInterval)}, details("second")})
	h.Add(id, Sample{Usage{At: at}, details("late")})
	got, _ := h.Latest(id)
	if !reflect.DeepEqual(got.Details, details("second")) {
		t.Fatalf("details = %+v, want the second sample's", got.Details)
	}
	got.Sensors.FanRPM[0], got.Sensors.Drives[0].Name, got.Pools[0].Name = 0, "changed", "changed"
	got.DiskDetails["/"] = DiskDetails{Pool: "changed"}
	if again, _ := h.Latest(id); !reflect.DeepEqual(again.Details, details("second")) {
		t.Fatal("Latest returned the history's own details")
	}
	h.Add(id, Sample{Usage: Usage{At: at.Add(2 * SampleInterval)}})
	if got, _ := h.Latest(id); !reflect.DeepEqual(got.Details, Details{}) {
		t.Fatalf("details after a sample without any = %+v, want none", got.Details)
	}
}

// Every node keeps an hour of every node's samples, and the smallest has
// 512 MB: what one sample costs of that is held to these sizes.
func TestHistoryEntriesStaySmall(t *testing.T) {
	if size := unsafe.Sizeof(Usage{}); size > 88 {
		t.Errorf("a Usage is %d bytes, want at most 88: a reading that only the latest sample needs belongs in Details", size)
	}
	if size := unsafe.Sizeof(DiskUsage{}); size > 40 {
		t.Errorf("a DiskUsage is %d bytes, want at most 40: a reading that only the latest sample needs belongs in DiskDetails", size)
	}
}

// BenchmarkHistoryHour reports the memory that one node's hour of samples
// holds, for a node with four disks, four drives, two pools and two fans.
func BenchmarkHistoryHour(b *testing.B) {
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	node := uuid.New()
	sample := func(i int) Sample {
		s := Sample{
			Usage{At: at.Add(time.Duration(i) * SampleInterval), GPU: GPUUsage{Available: true, MemUsed: new(uint64(i))}},
			Details{
				MemCache: new(uint64(i)), MemZFSCache: new(uint64(i)),
				Sensors:     Sensors{CPUCelsius: new(float64(i)), GPUCelsius: new(float64(i)), FanRPM: make([]uint32, 2), Drives: make([]DriveTemperature, 4)},
				DiskDetails: map[string]DiskDetails{},
			},
		}
		for range 2 {
			s.Pools = append(s.Pools, Pool{Size: new(uint64(i)), Allocated: new(uint64(i))})
		}
		for _, mount := range []string{"/", "/a", "/b", "/c"} {
			s.Disks = append(s.Disks, DiskUsage{Mount: mount})
			s.DiskDetails[mount] = DiskDetails{Free: new(uint64(i))}
		}
		return s
	}
	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	var held uint64
	for b.Loop() {
		before := heap()
		h := NewHistory()
		for i := range historyLen {
			h.Add(node, sample(i))
		}
		held = heap() - before
		runtime.KeepAlive(h)
	}
	b.ReportMetric(float64(held), "B/hour")
}

func TestHistoryLatestIsTheNewestSampleCopied(t *testing.T) {
	h := NewHistory()
	a, b := uuid.New(), uuid.New()
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	h.Add(a, Sample{Usage: Usage{At: at, CPUPercent: 1}})
	h.Add(a, Sample{Usage: Usage{At: at.Add(SampleInterval), CPUPercent: 2, Disks: []DiskUsage{{Mount: "/", Used: 1, Total: 2}}}})

	got, ok := h.Latest(a)
	if !ok || !got.At.Equal(at.Add(SampleInterval)) || got.CPUPercent != 2 {
		t.Fatalf("Latest = %+v, %v, want the second sample", got, ok)
	}
	got.Disks[0].Used = 99
	if again, _ := h.Latest(a); again.Disks[0].Used != 1 {
		t.Fatal("Latest returned the history's own Disks")
	}
	if got, ok := h.Latest(b); ok {
		t.Fatalf("Latest of a node with no samples = %+v, true", got)
	}
}

func TestHistoryForgetDropsTheNodesSamples(t *testing.T) {
	h := NewHistory()
	a, b := uuid.New(), uuid.New()
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	h.Add(a, Sample{Usage: Usage{At: at}})
	h.Add(b, Sample{Usage: Usage{At: at}})
	h.Forget(a)
	if got := h.Get(a); len(got) != 0 {
		t.Fatalf("a's samples after Forget = %+v, want none", got)
	}
	if got := h.Get(b); len(got) != 1 {
		t.Fatalf("b's samples after a's Forget = %+v, want its one", got)
	}
}

func TestHistoryIsPerNodeAndGetCopies(t *testing.T) {
	h := NewHistory()
	a, b := uuid.New(), uuid.New()
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	h.Add(a, Sample{Usage: Usage{At: at}})
	if got := h.Get(b); len(got) != 0 {
		t.Fatalf("unknown node has history: %+v", got)
	}
	h.Get(a)[0].CPUPercent = 99
	if h.Get(a)[0].CPUPercent != 0 {
		t.Fatal("Get returned the internal slice")
	}
}

// TestReadFactsOnThisMachine asserts only what holds on any machine: whether
// the GPU query succeeds, and whether there is a reportable disk, varies.
func TestReadFactsOnThisMachine(t *testing.T) {
	var logs bytes.Buffer // a failing GPU query logs a warning here
	f, err := ReadFacts(slog.New(slog.NewTextHandler(&logs, nil)), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if f.Cores == 0 || f.MemBytes == 0 {
		t.Fatalf("cores=%d mem=%d, want both > 0", f.Cores, f.MemBytes)
	}
	if f.Arch != runtime.GOARCH {
		t.Fatalf("arch = %q, want %q", f.Arch, runtime.GOARCH)
	}
	for _, d := range f.Disks {
		if d.Mount == "" || d.TotalBytes == 0 {
			t.Fatalf("bad disk %+v", d)
		}
	}
}

func TestDetectGPUReadsOnThisMachine(t *testing.T) {
	u, err := DetectGPU().Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !u.Available && (u.Percent != 0 || u.MemUsed != nil) {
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
		{"zfs pool", disk.PartitionStat{Device: "pool1", Mountpoint: "/pool1", Fstype: "zfs"}, true},
		{"zfs dataset", disk.PartitionStat{Device: "pool1/data", Mountpoint: "/pool1/data", Fstype: "zfs"}, true},
		{"zfs pool's snapshot", disk.PartitionStat{Device: "pool1@snap", Mountpoint: "/pool1/.zfs/snapshot/snap", Fstype: "zfs"}, false},
		{"zfs dataset's snapshot", disk.PartitionStat{Device: "pool1/data@snap", Mountpoint: "/pool1/data/.zfs/snapshot/snap", Fstype: "zfs"}, false},
		{"ext4 labelled with an @", disk.PartitionStat{Device: "/dev/mapper/a@b", Mountpoint: "/b", Fstype: "ext4"}, true},
		{"nfs", disk.PartitionStat{Device: "srv:/x", Mountpoint: "/mnt/x", Fstype: "nfs"}, false},
	}
	for _, c := range cases {
		if got := isReportableDisk(c.p); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// partition is a reportable ext4 partition of device mounted at mount.
func partition(device, mount string) disk.PartitionStat {
	return disk.PartitionStat{Device: device, Mountpoint: mount, Fstype: "ext4"}
}

// usageOf answers disk usage from a table. A mount missing from it fails as a
// vanished mount point does in disk.Usage: statfs's bare ENOENT.
func usageOf(table map[string]error) func(string) (*disk.UsageStat, error) {
	return func(mount string) (*disk.UsageStat, error) {
		err, ok := table[mount]
		if !ok {
			return nil, syscall.ENOENT
		}
		if err != nil {
			return nil, err
		}
		return &disk.UsageStat{Path: mount, Used: 1, Total: 3, Free: 1}, nil
	}
}

// measured is the reading that usageOf gives of the disk at mount.
func measured(mount string) DiskUsage {
	return DiskUsage{Mount: mount, Available: true, Used: 1, Total: 3}
}

func TestMeasureDisksSkipsVanishedMount(t *testing.T) {
	parts := []disk.PartitionStat{
		partition("/dev/sda1", "/"),
		partition("/dev/sdb1", "/media/usb"), // unmounted after listing
		partition("/dev/sdc1", "/mnt/gone"),  // first mount of sdc1 vanished...
		partition("/dev/sdc1", "/mnt/sdc"),   // ...so its next mount is measured
	}
	got := measureDisks(parts, usageOf(map[string]error{"/": nil, "/mnt/sdc": nil}))
	want := []DiskUsage{measured("/"), measured("/mnt/sdc")}
	if !reflect.DeepEqual(got.usage, want) || len(got.unreadable) != 0 {
		t.Fatalf("disks = %+v, unreadable %v; want %+v, and none unreadable", got.usage, got.unreadable, want)
	}
}

// A disk whose space cannot be read is unavailable, with why, and the
// other disks are measured.
func TestMeasureDisksReportsAnUnreadableDiskUnavailable(t *testing.T) {
	parts := []disk.PartitionStat{partition("/dev/sda1", "/"), partition("/dev/sdb1", "/data"), partition("/dev/sdc1", "/backup")}
	got := measureDisks(parts, usageOf(map[string]error{"/": nil, "/data": syscall.EIO, "/backup": nil}))
	want := []DiskUsage{measured("/"), {Mount: "/data"}, measured("/backup")}
	if !reflect.DeepEqual(got.usage, want) {
		t.Fatalf("disks = %+v, want %+v", got.usage, want)
	}
	if err := got.unreadable["/data"]; len(got.unreadable) != 1 || !errors.Is(err, syscall.EIO) || !strings.Contains(err.Error(), "/data") {
		t.Fatalf("unreadable = %v, want EIO naming /data", got.unreadable)
	}
}

func TestMeasureDisksOncePerDevice(t *testing.T) {
	parts := []disk.PartitionStat{partition("/dev/sda1", "/"), partition("/dev/sda1", "/bind")}
	got := measureDisks(parts, usageOf(map[string]error{"/": nil, "/bind": nil})).usage
	if len(got) != 1 || got[0].Mount != "/" {
		t.Fatalf("disks = %+v; want only /", got)
	}
}

// What an ordinary user can write is known of a disk that was measured, and
// the pool of any ZFS disk.
func TestMeasureDisksDetails(t *testing.T) {
	zfs := func(device, mount string) disk.PartitionStat {
		return disk.PartitionStat{Device: device, Mountpoint: mount, Fstype: "zfs"}
	}
	parts := []disk.PartitionStat{partition("/dev/sda1", "/"), zfs("pool1/data", "/data"), zfs("pool2", "/backup")}
	got := measureDisks(parts, usageOf(map[string]error{"/": nil, "/data": nil, "/backup": syscall.EIO})).details
	want := map[string]DiskDetails{"/": {Free: new(uint64(1))}, "/data": {Free: new(uint64(1)), Pool: "pool1"}, "/backup": {Pool: "pool2"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("details = %+v, want %+v", got, want)
	}
}

// The facts list each disk whose size was read, and leave out, logging it,
// each whose size was not.
func TestDiskFactsLeaveOutAnUnreadableDisk(t *testing.T) {
	var logs bytes.Buffer
	disks := []DiskUsage{{Mount: "/", Available: true, Used: 1, Total: 2}, {Mount: "/data"}}
	got := diskFacts(disks, map[string]error{"/data": syscall.EIO}, slog.New(slog.NewTextHandler(&logs, nil)))
	if len(got) != 1 || got[0].GetMount() != "/" || got[0].GetTotalBytes() != 2 {
		t.Fatalf("facts = %v, want / alone, of 2 bytes", got)
	}
	if n := bytes.Count(logs.Bytes(), []byte("\n")); n != 1 || !bytes.Contains(logs.Bytes(), []byte("mount=/data")) || !bytes.Contains(logs.Bytes(), []byte(syscall.EIO.Error())) {
		t.Fatalf("want one record naming /data and its error, got:\n%s", logs.String())
	}
}

// fakeLinuxRoots lays out the procfs and sysfs files the wired rule reads:
// a route table whose default route is on iface, and a sysfs entry for iface
// with the given subentries ("device", "wireless").
func fakeLinuxRoots(t *testing.T, iface string, entries ...string) (procRoot, sysRoot string) {
	t.Helper()
	procRoot, sysRoot = t.TempDir(), t.TempDir()
	route := "Iface\tDestination\tGateway\n" + "docker0\t000011AC\t00000000\n" + iface + "\t00000000\t0100A8C0\n"
	if err := os.MkdirAll(filepath.Join(procRoot, "net"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "net", "route"), []byte(route), 0o644); err != nil {
		t.Fatal(err)
	}
	ifaceDir := filepath.Join(sysRoot, "class", "net", iface)
	if err := os.MkdirAll(ifaceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if err := os.Mkdir(filepath.Join(ifaceDir, e), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return procRoot, sysRoot
}

func TestDefaultRouteWired(t *testing.T) {
	for name, tc := range map[string]struct {
		iface   string
		entries []string
		want    bool
	}{
		"physical wired": {"eth0", []string{"device"}, true},
		"wireless":       {"wlan0", []string{"device", "wireless"}, false},
		"tun":            {"tun0", nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			procRoot, sysRoot := fakeLinuxRoots(t, tc.iface, tc.entries...)
			got, err := defaultRouteWired(procRoot, sysRoot)
			if err != nil || got != tc.want {
				t.Fatalf("defaultRouteWired = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestDefaultRouteWiredWithoutDefaultRoute(t *testing.T) {
	procRoot, sysRoot := fakeLinuxRoots(t, "eth0", "device")
	if err := os.WriteFile(filepath.Join(procRoot, "net", "route"), []byte("Iface\tDestination\tGateway\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := defaultRouteWired(procRoot, sysRoot); err != nil || got {
		t.Fatalf("defaultRouteWired = %v, %v; want false", got, err)
	}
}

func TestDefaultRouteWiredWithoutRouteTable(t *testing.T) {
	if _, err := defaultRouteWired(t.TempDir(), t.TempDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want the missing route table", err)
	}
}

func TestParseProcNetRouteDefaultInterface(t *testing.T) {
	route := "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n" +
		"docker0\t000011AC\t00000000\t0001\t0\t0\t0\t0000FFFF\t0\t0\t0\n" +
		"wlan0\t00000000\t0100A8C0\t0003\t0\t0\t600\t00000000\t0\t0\t0\n"
	if got := parseProcNetRoute([]byte(route)); got != "wlan0" {
		t.Fatalf("got %q, want wlan0", got)
	}
	tun := "Iface\tDestination\tGateway\n" + "tun0\t00000000\t0100000A\n"
	if got := parseProcNetRoute([]byte(tun)); got != "tun0" {
		t.Fatalf("got %q, want tun0", got)
	}
}

func TestParseProcNetRouteNoDefaultRoute(t *testing.T) {
	if got := parseProcNetRoute([]byte("Iface\tDestination\tGateway\n" + "eth0\t0000A8C0\t00000000\n")); got != "" {
		t.Fatalf("got %q, want no interface", got)
	}
	if got := parseProcNetRoute(nil); got != "" {
		t.Fatalf("got %q for empty content", got)
	}
}

func TestParseRouteGetDefault(t *testing.T) {
	out := "   route to: default\ndestination: default\n       mask: default\n    gateway: 10.0.0.1\n  interface: en0\n      flags: <UP,GATEWAY>\n"
	if got := parseRouteGetDefault([]byte(out)); got != "en0" {
		t.Fatalf("got %q, want en0", got)
	}
	if got := parseRouteGetDefault([]byte("route to: default\n")); got != "" {
		t.Fatalf("got %q, want none", got)
	}
}

func TestRouteStderrMeansNoDefault(t *testing.T) {
	if !routeStderrMeansNoDefault([]byte("route: writing to routing socket: not in table\n")) {
		t.Fatal("no-default-route stderr not recognised")
	}
	if routeStderrMeansNoDefault([]byte("route: permission denied\n")) {
		t.Fatal("unrelated stderr taken for no default route")
	}
}

func TestMacDeviceIsWired(t *testing.T) {
	out := "\nHardware Port: Ethernet Adapter (en3)\nDevice: en3\nEthernet Address: 5e:ca\n\n" +
		"Hardware Port: Wi-Fi\nDevice: en0\nEthernet Address: aa:bb\n\n" +
		"Hardware Port: Thunderbolt Bridge\nDevice: bridge0\nEthernet Address: cc\n"
	for device, want := range map[string]bool{
		"en3":     true,  // Ethernet
		"en0":     false, // Wi-Fi
		"utun4":   false, // VPN tunnel: no hardware port
		"bridge0": true,
	} {
		if got := macDeviceIsWired([]byte(out), device); got != want {
			t.Errorf("%s: wired = %v, want %v", device, got, want)
		}
	}
	if macDeviceIsWired([]byte("Hardware Port: AirPort\nDevice: en1\n"), "en1") {
		t.Fatal("AirPort port reported wired")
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

func TestReadFactsSurvivesFailingGPUModelQuery(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	f, err := readFacts(context.Background(), log, t.TempDir(), func(context.Context) (string, error) {
		return "", errors.New("driver mismatch")
	}, func(string) DiskState {
		return DiskState{Encryption: pb.DiskEncryption_DISK_ENCRYPTION_NOT_ENCRYPTED}
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.GpuModel != "" {
		t.Fatalf("GpuModel = %q, want empty", f.GpuModel)
	}
	if n := bytes.Count(logs.Bytes(), []byte("\n")); n != 1 || !bytes.Contains(logs.Bytes(), []byte("driver mismatch")) || !bytes.Contains(logs.Bytes(), []byte("level=WARN")) {
		t.Fatalf("want exactly one warn record naming the error, got:\n%s", logs.String())
	}
}

func TestReadFactsReportsTheDiskProbe(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	dir := t.TempDir()
	var probed string
	f, err := readFacts(context.Background(), log, dir, func(context.Context) (string, error) { return "", nil },
		func(d string) DiskState {
			probed = d
			return DiskState{Encryption: pb.DiskEncryption_DISK_ENCRYPTION_UNKNOWN, Reason: "no way to tell"}
		})
	if err != nil {
		t.Fatal(err)
	}
	if probed != dir || f.DiskEncryption != pb.DiskEncryption_DISK_ENCRYPTION_UNKNOWN || f.DiskEncryptionReason != "no way to tell" {
		t.Fatalf("probed %q, facts %v %q", probed, f.DiskEncryption, f.DiskEncryptionReason)
	}
	if !bytes.Contains(logs.Bytes(), []byte("level=INFO")) || !bytes.Contains(logs.Bytes(), []byte("no way to tell")) {
		t.Fatalf("want an info record with the reason, got:\n%s", logs.String())
	}
}

func TestRunCommandErrors(t *testing.T) {
	ctx := context.Background()
	_, err := runCommand(ctx, "sh", "-c", "exit 3")
	if err == nil || strings.HasSuffix(err.Error(), ": ") {
		t.Fatalf("got %v, want an error without a dangling separator", err)
	}
	_, err = runCommand(ctx, "sh", "-c", "echo boom >&2; exit 3")
	if err == nil || !strings.HasSuffix(err.Error(), ": boom") {
		t.Fatalf("got %v, want stderr appended", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = runCommand(ctx, "sleep", "5"); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want the context error", err)
	}
}
