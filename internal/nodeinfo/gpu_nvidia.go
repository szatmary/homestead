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
// the first GPU.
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
	mib, err := strconv.ParseUint(strings.TrimSpace(fields[1]), 10, 64)
	if err != nil {
		return GPUUsage{}, fmt.Errorf("nvidia-smi memory %q: %w", fields[1], err)
	}
	return GPUUsage{Available: true, Percent: percent, MemUsed: mib << 20}, nil
}
