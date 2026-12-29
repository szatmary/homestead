package nodeinfo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
)

// fakeSysfs writes files, by their path under it, to a new directory.
func fakeSysfs(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestSysfsSensors(t *testing.T) {
	cases := map[string]struct {
		files  map[string]string
		want   Sensors
		drives []DriveTemperature
	}{
		"nothing": {},
		// An Intel board: its GPU has no sensor of its own. The drive that gives no temperature is left out, and
		// so is the fan with no tachometer.
		"intel": {
			files: map[string]string{
				"class/hwmon/hwmon0/name":                  "acpi_fan",
				"class/hwmon/hwmon0/fan1_input":            "",
				"class/hwmon/hwmon1/name":                  "acpitz",
				"class/hwmon/hwmon1/temp1_input":           "39000",
				"class/hwmon/hwmon2/name":                  "drivetemp",
				"class/hwmon/hwmon2/temp1_input":           "32000",
				"class/hwmon/hwmon2/device/block/sdb/size": "1",
				"class/hwmon/hwmon3/name":                  "drivetemp",
				"class/hwmon/hwmon3/temp1_input":           "27500",
				"class/hwmon/hwmon3/device/block/sda/size": "1",
				"class/hwmon/hwmon4/name":                  "drivetemp",
				"class/hwmon/hwmon4/temp1_input":           "0",
				"class/hwmon/hwmon4/device/block/sdc/size": "1",
				"class/hwmon/hwmon5/name":                  "coretemp",
				"class/hwmon/hwmon5/temp1_input":           "47600",
				"class/hwmon/hwmon5/temp2_input":           "45000",
				"class/drm/card0/gt/gt0/rc6_residency_ms":  "12314375",
				"class/thermal/thermal_zone0/type":         "acpitz",
				"class/thermal/thermal_zone0/temp":         "39000",
			},
			want:   Sensors{CPUCelsius: new(47.6)},
			drives: []DriveTemperature{{"sda", 27.5}, {"sdb", 32}},
		},
		// A Rockchip board, whose fan is stopped.
		"rockchip": {
			files: map[string]string{
				"class/hwmon/hwmon0/name":        "soc_thermal",
				"class/hwmon/hwmon0/temp1_input": "48076",
				"class/hwmon/hwmon5/name":        "gpu_thermal",
				"class/hwmon/hwmon5/temp1_input": "47153",
				"class/hwmon/hwmon8/name":        "pwmfan",
				"class/hwmon/hwmon8/fan1_input":  "0",
			},
			want: Sensors{CPUCelsius: new(48.076), GPUCelsius: new(47.153), FanRPM: []uint32{0}},
		},
		// A board whose CPU only a thermal zone measures: the CPU's own zone,
		// not ACPI's.
		"zones": {
			files: map[string]string{
				"class/thermal/thermal_zone0/type": "acpitz",
				"class/thermal/thermal_zone0/temp": "20000",
				"class/thermal/thermal_zone1/type": "cpu-thermal",
				"class/thermal/thermal_zone1/temp": "61000",
			},
			want: Sensors{CPUCelsius: new(61.0)},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			root := fakeSysfs(t, c.files)
			if got := sysfsSensors(root); !reflect.DeepEqual(got, c.want) {
				t.Errorf("sensors = %+v, want %+v", got, c.want)
			}
			if got := sysfsDrives(root); !reflect.DeepEqual(got, c.drives) {
				t.Errorf("drives = %+v, want %+v", got, c.drives)
			}
		})
	}
}

// The GPU's temperature is its source's, else its own sensor's; the CPU's
// stands in only for a GPU that is on the CPU's chip.
func TestGPUTemperature(t *testing.T) {
	cpu, own, sources := new(50.0), new(60.0), new(70.0)
	for name, c := range map[string]struct {
		sensors Sensors
		gpu     GPUReading
		want    *float64
	}{
		"the source's":           {Sensors{CPUCelsius: cpu, GPUCelsius: own}, GPUReading{Celsius: sources}, sources},
		"its own sensor's":       {Sensors{CPUCelsius: cpu, GPUCelsius: own}, GPUReading{OnCPU: true}, own},
		"the CPU's":              {Sensors{CPUCelsius: cpu}, GPUReading{OnCPU: true}, cpu},
		"none, on its own board": {Sensors{CPUCelsius: cpu}, GPUReading{}, nil},
	} {
		if got := gpuTemperature(c.gpu, c.sensors); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// An Intel GPU's use is the share of the time between two readings that it
// was awake: none for the first reading, nor after the counter went back.
func TestIntelSource(t *testing.T) {
	root := fakeSysfs(t, map[string]string{"class/drm/card0/gt/gt0/rc6_residency_ms": "1000"})
	at := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	s := &intelSource{counter: intelIdleCounters(root)[0], now: func() time.Time { return at }}
	for _, step := range []struct {
		after   time.Duration
		counter string
		want    GPUUsage
	}{
		{0, "1000", GPUUsage{}},
		{5 * time.Second, "6000", GPUUsage{Available: true}},
		{5 * time.Second, "11003", GPUUsage{Available: true}}, // idle longer than the time that passed
		{4 * time.Second, "14003", GPUUsage{Available: true, Percent: 25}},
		{5 * time.Second, "14003", GPUUsage{Available: true, Percent: 100}},
		{5 * time.Second, "20", GPUUsage{}},
		{4 * time.Second, "3020", GPUUsage{Available: true, Percent: 25}},
	} {
		at = at.Add(step.after)
		if err := os.WriteFile(s.counter, []byte(step.counter+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Read(context.Background()); err != nil || !reflect.DeepEqual(got, GPUReading{GPUUsage: step.want, OnCPU: true}) {
			t.Fatalf("at counter %s: %+v, %v; want %+v", step.counter, got, err, step.want)
		}
	}
	if err := os.Remove(s.counter); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Read(context.Background()); err == nil {
		t.Fatal("a counter that is gone was read without an error")
	}
}

func TestParseRockchip(t *testing.T) {
	got, err := parseRockchip("7@300000000Hz")
	if want := (GPUUsage{Available: true, Percent: 7}); err != nil || got != want {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
	for _, load := range []string{"", "7", "x@300000000Hz"} {
		if _, err := parseRockchip(load); err == nil {
			t.Errorf("load %q was read without an error", load)
		}
	}
}

// An Intel Mac's driver publishes no memory figure.
func TestParseIoregIntel(t *testing.T) {
	got, err := parseIoreg([]byte(`"PerformanceStatistics" = {"Device Utilization %"=2,"vramFreeBytes"=0}`))
	if want := (GPUUsage{Available: true, Percent: 2}); err != nil || got != want {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
}

func TestParsePools(t *testing.T) {
	got, err := parsePools([]byte("pool1\t160000000000000\t124000000000000\tONLINE\nbackup\t100\t7\tDEGRADED\n"))
	want := []Pool{
		{"backup", new(uint64(100)), new(uint64(7)), "DEGRADED"},
		{"pool1", new(uint64(160000000000000)), new(uint64(124000000000000)), "ONLINE"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
	if got, err := parsePools(nil); err != nil || got != nil {
		t.Fatalf("no pools = %+v, %v", got, err)
	}
	for _, out := range []string{"pool1\t1\t2\n", "pool1\tx\t2\tONLINE\n", "pool1\t1\tx\tONLINE\n"} {
		if _, err := parsePools([]byte(out)); err == nil {
			t.Errorf("%q was read without an error", out)
		}
	}
}

// zpool has no figures for a pool it can't open: the pool keeps its name and
// health, and the others their figures.
func TestParsePoolsOfAnUnavailablePool(t *testing.T) {
	got, err := parsePools([]byte("pool1\t100\t7\tONLINE\npool2\t-\t-\tFAULTED\n"))
	want := []Pool{{"pool1", new(uint64(100)), new(uint64(7)), "ONLINE"}, {Name: "pool2", Health: "FAULTED"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
}

// Without ZFS nothing runs and nothing fails; with it, a zpool that is
// missing or fails is an error.
func TestReadPools(t *testing.T) {
	without := func() (bool, error) { return false, nil }
	with := func() (bool, error) { return true, nil }
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if got, err := readPools(t.Context(), with); err == nil {
		t.Errorf("a missing zpool read as %+v without an error", got)
	}
	zpool := func(script string) {
		if err := os.WriteFile(filepath.Join(bin, "zpool"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	zpool("exit 1")
	if got, err := readPools(t.Context(), without); err != nil || got != nil {
		t.Errorf("a machine without ZFS = %+v, %v; want no pools and no error", got, err)
	}
	if got, err := readPools(t.Context(), with); err == nil {
		t.Errorf("a failing zpool read as %+v without an error", got)
	}
	zpool(`printf 'pool1\t100\t7\tONLINE\n'`)
	want := []Pool{{"pool1", new(uint64(100)), new(uint64(7)), "ONLINE"}}
	if got, err := readPools(t.Context(), with); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("pools = %+v, %v; want %+v", got, err, want)
	}
	unknown := errors.New("permission denied")
	if _, err := readPools(t.Context(), func() (bool, error) { return false, unknown }); !errors.Is(err, unknown) {
		t.Errorf("err = %v, want why it can't tell whether the machine has ZFS", err)
	}
}

func TestPoolOf(t *testing.T) {
	for _, c := range []struct {
		part disk.PartitionStat
		want string
	}{
		{disk.PartitionStat{Fstype: "zfs", Device: "pool1/app1/data"}, "pool1"},
		{disk.PartitionStat{Fstype: "zfs", Device: "pool1"}, "pool1"},
		{disk.PartitionStat{Fstype: "ext4", Device: "/dev/sda1"}, ""},
	} {
		if got := poolOf(c.part); got != c.want {
			t.Errorf("the pool of %s is %q, want %q", c.part.Device, got, c.want)
		}
	}
}

func TestParseCaches(t *testing.T) {
	arc, err := parseArcSize([]byte("name type data\nhits 4 9\nsize                            4    6705648640\nc_max 4 1\n"))
	if err != nil || arc != 6705648640 {
		t.Errorf("arc size = %d, %v", arc, err)
	}
	if _, err := parseArcSize([]byte("hits 4 9\n")); err == nil {
		t.Error("arcstats with no size were read without an error")
	}
	cache, err := parseVMStat([]byte("Mach Virtual Memory Statistics: (page size of 4096 bytes)\nPages free:      25788.\nFile-backed pages:                      2293440.\n"))
	if err != nil || cache != 2293440*4096 {
		t.Errorf("file-backed memory = %d, %v", cache, err)
	}
	if _, err := parseVMStat([]byte("nothing\n")); err == nil {
		t.Error("vm_stat garbage was read without an error")
	}
}
