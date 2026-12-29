package nodeinfo

// hasZFS reports whether the kernel has ZFS loaded, which it can lack though
// the zpool command is installed.
func hasZFS() (bool, error) { return pathExists("/proc/spl/kstat/zfs") }
