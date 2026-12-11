//go:build !linux

package devices

import "errors"

// ReadACL returns an error: device ACLs are Linux's, and only Linux nodes
// share devices.
func ReadACL(path string) ([]byte, error) {
	return nil, errors.New("devices: device ACLs are read only on Linux")
}
