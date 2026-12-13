package storage

// keptByPrivacy reports whether err, an error of opening or listing dir, is
// a privacy protection's, as macOS has: never, on Linux.
func keptByPrivacy(dir string, err error) bool { return false }
