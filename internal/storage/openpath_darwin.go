package storage

import (
	"os"
	"strconv"
)

// openFilePath is a path that leads to f, an open file, itself, whatever
// path led to it: opening its /dev/fd file duplicates it.
func openFilePath(f *os.File) string { return "/dev/fd/" + strconv.Itoa(int(f.Fd())) }
