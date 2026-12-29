package nodeinfo

import (
	"testing"

	"github.com/shirou/gopsutil/v4/mem"
)

// The page cache's figure is a copy: a pointer into the memory statistics
// would keep all of them for as long as the sample.
func TestReadCachesCopies(t *testing.T) {
	vm := &mem.VirtualMemoryStat{Cached: 7}
	cache, _, err := readCaches(t.Context(), vm)
	if err != nil {
		t.Fatal(err)
	}
	if cache == &vm.Cached || *cache != 7 {
		t.Fatalf("page cache = %d at %p, want 7 outside the statistics", *cache, cache)
	}
}
