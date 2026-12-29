package nodeinfo

import "context"

// readSensors reads the sensors the kernel exposes in sysfs. One that gives
// no reading is one the machine lacks, not a failure: sysfs lists sensors
// that are not wired up, and these fail to read. The drives' are read apart
// (readDrives).
func readSensors() (Sensors, error) {
	return sysfsSensors("/sys"), nil
}

// readDrives reads the drives' temperatures. One that gives none, as when it
// is asleep, is left out, not a failure.
func readDrives(context.Context) ([]DriveTemperature, error) {
	return sysfsDrives("/sys"), nil
}
