package nodeinfo

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
)

var (
	ioregUtilization = regexp.MustCompile(`"Device Utilization %"=(\d+)`)
	ioregMemInUse    = regexp.MustCompile(`"In use system memory"=(\d+)`)
	ioregModel       = regexp.MustCompile(`"model" = "([^"]*)"`)
)

// macSource reads the figures macOS's graphics driver publishes, for an Apple
// or an Intel GPU.
type macSource struct{}

func (macSource) Read(ctx context.Context) (GPUReading, error) {
	out, err := ioregAccelerator(ctx)
	if err != nil {
		return GPUReading{}, err
	}
	usage, err := parseIoreg(out)
	return GPUReading{GPUUsage: usage}, err
}

func ioregAccelerator(ctx context.Context) ([]byte, error) {
	return runCommand(ctx, "ioreg", "-r", "-d", "1", "-w", "0", "-c", "IOAccelerator")
}

// parseIoreg extracts "Device Utilization %" and "In use system memory" from
// `ioreg -r -d 1 -w 0 -c IOAccelerator` output. An Intel GPU's driver
// publishes no memory figure, and its reading has none.
func parseIoreg(out []byte) (GPUUsage, error) {
	util := ioregUtilization.FindSubmatch(out)
	if util == nil {
		return GPUUsage{}, fmt.Errorf(`ioreg output has no "Device Utilization %%" statistic`)
	}
	percent, err := strconv.ParseFloat(string(util[1]), 64)
	if err != nil {
		return GPUUsage{}, fmt.Errorf("ioreg device utilization: %w", err)
	}
	mem := ioregMemInUse.FindSubmatch(out)
	if mem == nil {
		return GPUUsage{Available: true, Percent: percent}, nil
	}
	used, err := strconv.ParseUint(string(mem[1]), 10, 64)
	if err != nil {
		return GPUUsage{}, fmt.Errorf("ioreg in-use memory: %w", err)
	}
	return GPUUsage{Available: true, Percent: percent, MemUsed: &used}, nil
}

// parseIoregModel returns the accelerator's "model" property, or "" when the
// output has none.
func parseIoregModel(out []byte) string {
	m := ioregModel.FindSubmatch(out)
	if m == nil {
		return ""
	}
	return string(m[1])
}
