package nodeinfo

import (
	"context"

	"github.com/shirou/gopsutil/v4/mem"
)

// readCaches is the memory that holds the page cache. A Mac reports nothing
// of ZFS's.
func readCaches(ctx context.Context, _ *mem.VirtualMemoryStat) (cache, zfsCache *uint64, err error) {
	out, err := runCommand(ctx, "vm_stat")
	if err != nil {
		return nil, nil, err
	}
	size, err := parseVMStat(out)
	if err != nil {
		return nil, nil, err
	}
	return &size, nil, nil
}
