package nodeinfo

// readSensors reads the sensors the kernel exposes in sysfs. One that gives
// no reading is one the machine lacks, not a failure: sysfs lists sensors
// that are not wired up, and drives that are asleep, and these fail to read.
func readSensors() (Sensors, error) {
	return sysfsSensors("/sys"), nil
}
