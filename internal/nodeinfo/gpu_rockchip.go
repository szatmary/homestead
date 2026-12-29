package nodeinfo

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// rockchipLoads lists the load files that the devfreq driver of a Rockchip
// board's GPU exposes under sysRoot.
func rockchipLoads(sysRoot string) []string {
	return mustGlob(filepath.Join(sysRoot, "class/devfreq/*.gpu/load"))
}

type rockchipSource struct{ load string }

func (s rockchipSource) Read(context.Context) (GPUReading, error) {
	load, err := readLine(s.load)
	if err != nil {
		return GPUReading{}, err
	}
	usage, err := parseRockchip(load)
	return GPUReading{GPUUsage: usage}, err
}

// parseRockchip parses a devfreq load such as "7@300000000Hz": 7% busy, at
// 300 MHz. The GPU shares the machine's memory, so it has no memory figure.
func parseRockchip(load string) (GPUUsage, error) {
	busy, _, found := strings.Cut(load, "@")
	percent, err := strconv.ParseFloat(busy, 64)
	if !found || err != nil {
		return GPUUsage{}, fmt.Errorf("devfreq load %q: want \"<percent>@<frequency>\"", load)
	}
	return GPUUsage{Available: true, Percent: percent}, nil
}
