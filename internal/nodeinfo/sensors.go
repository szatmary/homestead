package nodeinfo

// Sensors are the temperatures and fan speeds of one sample. A sensor that
// the machine does not have, or that gives no reading, is left out: it is
// never a reading of zero.
type Sensors struct {
	CPUCelsius *float64
	GPUCelsius *float64 // the CPU's, for an Intel GPU, which is on its chip and has no sensor
	FanRPM     []uint32 // one for each fan that reports its speed; 0 is a fan that is stopped
	Drives     []DriveTemperature
}

// DriveTemperature is the temperature of one physical drive.
type DriveTemperature struct {
	Name    string // the kernel's name for it, such as "sda"
	Celsius float64
}
