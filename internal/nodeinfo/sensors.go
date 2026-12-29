package nodeinfo

// Sensors are the temperatures and fan speeds of one sample. A sensor that
// the machine does not have, or that gives no reading, is left out: it is
// never a reading of zero.
type Sensors struct {
	CPUCelsius *float64
	GPUCelsius *float64 // see gpuTemperature
	FanRPM     []uint32 // one for each fan that reports its speed; 0 is a fan that is stopped
	Drives     []DriveTemperature
}

// gpuTemperature is the temperature of the GPU that was read as gpu, on a
// machine whose sensors read as sensors: the source's own, else the GPU's
// sensor's, else, for a GPU on the CPU's chip, the CPU's.
func gpuTemperature(gpu GPUReading, sensors Sensors) *float64 {
	switch {
	case gpu.Celsius != nil:
		return gpu.Celsius
	case sensors.GPUCelsius == nil && gpu.OnCPU:
		return sensors.CPUCelsius
	}
	return sensors.GPUCelsius
}

// DriveTemperature is the temperature of one physical drive.
type DriveTemperature struct {
	Name    string // the kernel's name for it, such as "sda"
	Celsius float64
}
