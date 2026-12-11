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
	out, err := runCommand(ctx, nvidiaSMI, "--query-gpu=utilization.gpu,memory.used", "--format=csv,noheader,nounits")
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

// parseNvidiaSMI parses `utilization.gpu,memory.used` CSV (percent, MiB) for
// the first GPU. A GPU that shares the machine's memory reports its memory
// used as not available: its reading has no memory figure.
func parseNvidiaSMI(out []byte) (GPUUsage, error) {
	first, _, _ := strings.Cut(string(out), "\n")
	fields := strings.Split(first, ",")
	if len(fields) != 2 {
		return GPUUsage{}, fmt.Errorf("nvidia-smi output %q: want \"<percent>, <MiB>\"", strings.TrimSpace(string(out)))
	}
	percent, err := strconv.ParseFloat(strings.TrimSpace(fields[0]), 64)
	if err != nil {
		return GPUUsage{}, fmt.Errorf("nvidia-smi utilization %q: %w", fields[0], err)
	}
	mem := strings.TrimSpace(fields[1])
	if mem == nvidiaNotAvailable {
		return GPUUsage{Available: true, Percent: percent}, nil
	}
	mib, err := strconv.ParseUint(mem, 10, 64)
	if err != nil {
		return GPUUsage{}, fmt.Errorf("nvidia-smi memory %q: %w", fields[1], err)
	}
	return GPUUsage{Available: true, Percent: percent, MemUsed: new(mib << 20)}, nil
}
