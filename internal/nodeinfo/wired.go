package nodeinfo

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// defaultRouteWired is the Linux wired rule, with the procfs and sysfs roots
// as parameters so it is tested on every platform: the default route in
// <procRoot>/net/route is on a physical wired interface, one with a
// <sysRoot>/class/net/<if>/device entry and no wireless entry. No default
// route, or a virtual interface (tun, wg, bridge), is not wired.
func defaultRouteWired(procRoot, sysRoot string) (bool, error) {
	route, err := os.ReadFile(filepath.Join(procRoot, "net", "route"))
	if err != nil {
		return false, err
	}
	iface := parseProcNetRoute(route)
	if iface == "" {
		return false, nil
	}
	ifaceDir := filepath.Join(sysRoot, "class", "net", iface)
	physical, err := pathExists(filepath.Join(ifaceDir, "device"))
	if err != nil || !physical {
		return false, err
	}
	wireless, err := pathExists(filepath.Join(ifaceDir, "wireless"))
	return !wireless, err
}

func pathExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, err
}
