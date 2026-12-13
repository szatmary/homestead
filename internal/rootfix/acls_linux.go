package rootfix

import (
	"errors"

	"golang.org/x/sys/unix"
)

// KeepsACLs reports whether the filesystem of the folder at path keeps
// POSIX ACLs: it reads the folder's access ACL, which one that keeps none
// refuses as unsupported.
func KeepsACLs(path string) (bool, error) {
	switch _, err := unix.Getxattr(path, "system.posix_acl_access", nil); {
	case err == nil, errors.Is(err, unix.ENODATA):
		return true, nil
	case errors.Is(err, unix.EOPNOTSUPP):
		return false, nil
	default:
		return false, err
	}
}
