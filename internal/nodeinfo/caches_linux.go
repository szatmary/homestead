package nodeinfo

import (
	"context"
	"errors"
	"io/fs"
	"os"

	"github.com/shirou/gopsutil/v4/mem"
)

// readCaches is the memory that holds the page cache, and ZFS's cache on a
// machine that has ZFS.
func readCaches(_ context.Context, vm *mem.VirtualMemoryStat) (cache, zfsCache *uint64, err error) {
	stats, err := os.ReadFile("/proc/spl/kstat/zfs/arcstats")
	if errors.Is(err, fs.ErrNotExist) {
		return &vm.Cached, nil, nil
	}
	if err != nil {
		return &vm.Cached, nil, err
	}
	size, err := parseArcSize(stats)
	if err != nil {
		return &vm.Cached, nil, err
	}
	return &vm.Cached, &size, nil
}
