package nodeinfo

import (
	"fmt"
	"regexp"
	"strconv"
)

var (
	arcSize         = regexp.MustCompile(`(?m)^size\s+\d+\s+(\d+)$`)
	vmStatPageSize  = regexp.MustCompile(`page size of (\d+) bytes`)
	vmStatFilePages = regexp.MustCompile(`(?m)^File-backed pages:\s+(\d+)\.$`)
)

// parseArcSize is the size in bytes of ZFS's cache, from its arcstats.
func parseArcSize(stats []byte) (uint64, error) {
	m := arcSize.FindSubmatch(stats)
	if m == nil {
		return 0, fmt.Errorf("arcstats has no size line")
	}
	return strconv.ParseUint(string(m[1]), 10, 64)
}

// parseVMStat is the size in bytes of a Mac's page cache, from vm_stat: its
// file-backed pages.
func parseVMStat(out []byte) (uint64, error) {
	size, pages := vmStatPageSize.FindSubmatch(out), vmStatFilePages.FindSubmatch(out)
	if size == nil || pages == nil {
		return 0, fmt.Errorf("vm_stat output has no page size, or no file-backed pages")
	}
	pageSize, err := strconv.ParseUint(string(size[1]), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("vm_stat page size: %w", err)
	}
	count, err := strconv.ParseUint(string(pages[1]), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("vm_stat file-backed pages: %w", err)
	}
	return pageSize * count, nil
}
