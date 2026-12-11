package devices

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// aclAttribute is the extended attribute that holds a file's access ACL.
const aclAttribute = "system.posix_acl_access"

// ReadACL returns the access ACL of the file at path, as the kernel encodes
// it in its system.posix_acl_access attribute; nil when it has none.
func ReadACL(path string) ([]byte, error) {
	for {
		size, err := unix.Getxattr(path, aclAttribute, nil)
		if errors.Is(err, unix.ENODATA) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("getxattr %s: %w", aclAttribute, err)
		}
		acl := make([]byte, size)
		n, err := unix.Getxattr(path, aclAttribute, acl)
		switch {
		case errors.Is(err, unix.ERANGE): // it grew between the calls
			continue
		case errors.Is(err, unix.ENODATA):
			return nil, nil
		case err != nil:
			return nil, fmt.Errorf("getxattr %s: %w", aclAttribute, err)
		}
		return acl[:n], nil
	}
}
