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

type appleSource struct{}

func (appleSource) Read(ctx context.Context) (GPUUsage, error) {
	out, err := ioregAccelerator(ctx)
	if err != nil {
		return GPUUsage{}, err
	}
	return parseIoreg(out)
}

func ioregAccelerator(ctx context.Context) ([]byte, error) {
	return runCommand(ctx, "ioreg", "-r", "-d", "1", "-w", "0", "-c", "IOAccelerator")
}

// parseIoreg extracts "Device Utilization %" and "In use system memory" from
// `ioreg -r -d 1 -w 0 -c IOAccelerator` output.
func parseIoreg(out []byte) (GPUUsage, error) {
	util := ioregUtilization.FindSubmatch(out)
	if util == nil {
		return GPUUsage{}, fmt.Errorf(`ioreg output has no "Device Utilization %%" statistic`)
	}
	mem := ioregMemInUse.FindSubmatch(out)
	if mem == nil {
		return GPUUsage{}, fmt.Errorf(`ioreg output has no "In use system memory" statistic`)
	}
	percent, err := strconv.ParseFloat(string(util[1]), 64)
	if err != nil {
		return GPUUsage{}, fmt.Errorf("ioreg device utilization: %w", err)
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
