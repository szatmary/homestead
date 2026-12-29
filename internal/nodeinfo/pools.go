package nodeinfo

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/shirou/gopsutil/v4/disk"
)

// Pool is a ZFS pool: its raw size and what is allocated of it, parity
// included, and its health as zpool says it, "ONLINE" when all is well. Size
// and Allocated are nil for a pool that zpool has no figures for, as one that
// is FAULTED.
type Pool struct {
	Name            string
	Size, Allocated *uint64
	Health          string
}

// zpoolCommand lists the machine's pools. Any account may run it.
const zpoolCommand = "zpool"

// noPoolFigure is what zpool prints for a figure of a pool it can't open.
const noPoolFigure = "-"

// readPools lists the machine's ZFS pools, by name; none, without running
// anything, for a machine that hasZFS says has no ZFS.
func readPools(ctx context.Context, hasZFS func() (bool, error)) ([]Pool, error) {
	if has, err := hasZFS(); err != nil || !has {
		return nil, err
	}
	out, err := runCommand(ctx, zpoolCommand, "list", "-Hp", "-o", "name,size,allocated,health")
	if err != nil {
		return nil, err
	}
	return parsePools(out)
}

// parsePools parses `zpool list -Hp -o name,size,allocated,health`: a line
// for each pool, of fields that tabs separate.
func parsePools(out []byte) ([]Pool, error) {
	var pools []Pool
	for line := range strings.Lines(string(out)) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 4 {
			return nil, fmt.Errorf("zpool list line %q: want 4 fields", line)
		}
		size, err := parsePoolFigure(f[1])
		if err != nil {
			return nil, fmt.Errorf("zpool list size of %s: %w", f[0], err)
		}
		allocated, err := parsePoolFigure(f[2])
		if err != nil {
			return nil, fmt.Errorf("zpool list allocation of %s: %w", f[0], err)
		}
		pools = append(pools, Pool{Name: f[0], Size: size, Allocated: allocated, Health: f[3]})
	}
	slices.SortFunc(pools, func(a, b Pool) int { return cmp.Compare(a.Name, b.Name) })
	return pools, nil
}

// parsePoolFigure parses a size in bytes; nil when zpool has none.
func parsePoolFigure(text string) (*uint64, error) {
	if text == noPoolFigure {
		return nil, nil
	}
	n, err := strconv.ParseUint(text, 10, 64)
	return &n, err
}

// poolOf is the ZFS pool p is in, or "" if p is not ZFS. A ZFS partition's
// device is its dataset, such as "pool1/data", which starts with the pool.
func poolOf(p disk.PartitionStat) string {
	if p.Fstype != "zfs" {
		return ""
	}
	pool, _, _ := strings.Cut(p.Device, "/")
	return pool
}
