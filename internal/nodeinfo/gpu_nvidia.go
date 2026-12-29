package nodeinfo

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// nvidiaSMI is NVIDIA's management tool, the source of NVIDIA GPU facts and
// usage.
const nvidiaSMI = "nvidia-smi"

// nvidiaNotAvailable is what nvidia-smi prints for a figure the GPU does not
// have, such as the memory used of a GPU that shares the machine's memory.
const nvidiaNotAvailable = "[N/A]"

// hasNvidiaSMI reports whether nvidia-smi is on PATH.
func hasNvidiaSMI() bool {
	_, err := exec.LookPath(nvidiaSMI)
	return err == nil
}

type nvidiaSource struct{}

func (nvidiaSource) Read(ctx context.Context) (GPUUsage, error) {
	out, err := runCommand(ctx, nvidiaSMI, "--query-gpu=utilization.gpu,memory.used,temperature.gpu", "--format=csv,noheader,nounits")
	if err != nil {
		return GPUUsage{}, err
	}
	return parseNvidiaSMI(out)
}

// nvidiaModel returns the name of the first NVIDIA GPU.
func nvidiaModel(ctx context.Context) (string, error) {
	out, err := runCommand(ctx, nvidiaSMI, "--query-gpu=name", "--format=csv,noheader")
	if err != nil {
		return "", err
	}
	return parseNvidiaName(out), nil
}

// parseNvidiaName returns the first line of `--query-gpu=name` output.
func parseNvidiaName(out []byte) string {
	first, _, _ := strings.Cut(string(out), "\n")
	return strings.TrimSpace(first)
}

// parseNvidiaSMI parses `utilization.gpu,memory.used,temperature.gpu` CSV
// (percent, MiB, degrees Celsius) for the first GPU. A GPU that shares the
// machine's memory reports its memory used as not available: its reading has
// no memory figure.
func parseNvidiaSMI(out []byte) (GPUUsage, error) {
	first, _, _ := strings.Cut(string(out), "\n")
	fields := strings.Split(first, ",")
	if len(fields) != 3 {
		return GPUUsage{}, fmt.Errorf("nvidia-smi output %q: want \"<percent>, <MiB>, <degrees>\"", strings.TrimSpace(string(out)))
	}
	percent, err := strconv.ParseFloat(strings.TrimSpace(fields[0]), 64)
	if err != nil {
		return GPUUsage{}, fmt.Errorf("nvidia-smi utilization %q: %w", fields[0], err)
	}
	usage := GPUUsage{Available: true, Percent: percent}
	if mem := strings.TrimSpace(fields[1]); mem != nvidiaNotAvailable {
		mib, err := strconv.ParseUint(mem, 10, 64)
		if err != nil {
			return GPUUsage{}, fmt.Errorf("nvidia-smi memory %q: %w", fields[1], err)
		}
		usage.MemUsed = new(mib << 20)
	}
	if celsius := strings.TrimSpace(fields[2]); celsius != nvidiaNotAvailable {
		degrees, err := strconv.ParseFloat(celsius, 64)
		if err != nil {
			return GPUUsage{}, fmt.Errorf("nvidia-smi temperature %q: %w", fields[2], err)
		}
		usage.Celsius = &degrees
	}
	return usage, nil
}
