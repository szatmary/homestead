package storage

import (
	"os"
	"strconv"
)

// openFilePath is a path that leads to f, an open file, itself, whatever
// path led to it: its /proc link.
func openFilePath(f *os.File) string { return "/proc/self/fd/" + strconv.Itoa(int(f.Fd())) }
