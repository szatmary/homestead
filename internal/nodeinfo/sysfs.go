package nodeinfo

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// cpuSensors are the kernel drivers, and the thermal zones, that measure a
// CPU, the best first: Intel's and AMD's whole-package sensors, those of ARM
// boards, and last ACPI's, which on some machines, such as NVIDIA's GB10, is
// the only one.
var (
	cpuDrivers = []string{"coretemp", "k10temp", "zenpower", "cpu_thermal", "soc_thermal"}
	cpuZones   = []string{"x86_pkg_temp", "cpu-thermal", "cpu_thermal", "soc-thermal", "soc_thermal", "acpitz"}
)

// gpuDrivers are those that measure a GPU: AMD's, and Rockchip boards'.
var gpuDrivers = []string{"amdgpu", "gpu_thermal"}

// driveDrivers are those that measure a drive: SATA's and NVMe's.
var driveDrivers = []string{"drivetemp", "nvme"}

// sysfsSensors reads the sensors under sysRoot, but for the drives'
// (sysfsDrives). sysRoot is /sys on a real machine; it is a parameter so tests
// can supply a fake tree.
func sysfsSensors(sysRoot string) Sensors {
	var s Sensors
	monitors := map[string][]string{} // the hwmon directories, by driver
	for _, dir := range mustGlob(filepath.Join(sysRoot, "class/hwmon/hwmon*")) {
		driver, err := readLine(filepath.Join(dir, "name"))
		if err != nil {
			continue
		}
		monitors[driver] = append(monitors[driver], dir)
		for _, fan := range mustGlob(filepath.Join(dir, "fan*_input")) {
			if rpm, err := readUint(fan); err == nil {
				s.FanRPM = append(s.FanRPM, uint32(rpm))
			}
		}
	}
	s.CPUCelsius = firstTemperature(monitors, cpuDrivers)
	if s.CPUCelsius == nil {
		s.CPUCelsius = zoneTemperature(sysRoot, cpuZones)
	}
	s.GPUCelsius = firstTemperature(monitors, gpuDrivers)
	return s
}

// sysfsDrives reads the temperature of each drive under sysRoot that gives
// one, ordered by name. The kernel asks the drive itself, so a failing drive
// can block it.
func sysfsDrives(sysRoot string) []DriveTemperature {
	var drives []DriveTemperature
	for _, dir := range mustGlob(filepath.Join(sysRoot, "class/hwmon/hwmon*")) {
		driver, err := readLine(filepath.Join(dir, "name"))
		if err != nil || !slices.Contains(driveDrivers, driver) {
			continue
		}
		if c := milliCelsius(filepath.Join(dir, "temp1_input")); c != nil {
			drives = append(drives, DriveTemperature{Name: driveName(dir), Celsius: *c})
		}
	}
	slices.SortFunc(drives, func(a, b DriveTemperature) int { return cmp.Compare(a.Name, b.Name) })
	return drives
}

// firstTemperature is the first reading of the first of drivers that has one.
func firstTemperature(monitors map[string][]string, drivers []string) *float64 {
	for _, driver := range drivers {
		for _, dir := range monitors[driver] {
			// The first sensor is the whole package's; each core's follow it.
			if c := milliCelsius(filepath.Join(dir, "temp1_input")); c != nil {
				return c
			}
		}
	}
	return nil
}

// zoneTemperature is the reading of the first of zones, types of thermal
// zone, that has one.
func zoneTemperature(sysRoot string, zones []string) *float64 {
	dirs := mustGlob(filepath.Join(sysRoot, "class/thermal/thermal_zone*"))
	for _, zone := range zones {
		for _, dir := range dirs {
			if kind, err := readLine(filepath.Join(dir, "type")); err != nil || kind != zone {
				continue
			}
			if c := milliCelsius(filepath.Join(dir, "temp")); c != nil {
				return c
			}
		}
	}
	return nil
}

// driveName is the name of the drive that the hwmon directory dir measures:
// its block device's for SATA, and its controller's, such as "nvme0", for
// NVMe.
func driveName(dir string) string {
	device := filepath.Join(dir, "device")
	if blocks := mustGlob(filepath.Join(device, "block/*")); len(blocks) > 0 {
		return filepath.Base(blocks[0])
	}
	if target, err := filepath.EvalSymlinks(device); err == nil {
		return filepath.Base(target)
	}
	return filepath.Base(dir)
}

// milliCelsius reads a temperature in thousandths of a degree; nil when it
// can't be read, or is zero or less, as that of a sensor that is not wired
// up is.
func milliCelsius(path string) *float64 {
	line, err := readLine(path)
	if err != nil {
		return nil
	}
	milli, err := strconv.ParseInt(line, 10, 64)
	if err != nil || milli <= 0 {
		return nil
	}
	return new(float64(milli) / 1000)
}

// readUint reads the one number in the file at path.
func readUint(path string) (uint64, error) {
	line, err := readLine(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(line, 10, 64)
}

// readLine reads the one line of text in the file at path.
func readLine(path string) (string, error) {
	content, err := os.ReadFile(path)
	return strings.TrimSpace(string(content)), err
}
