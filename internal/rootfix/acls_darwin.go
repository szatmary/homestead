package rootfix

import "golang.org/x/sys/unix"

// pcExtendedSecurity is _PC_EXTENDED_SECURITY_NP, the pathconf name of
// whether a filesystem keeps ACLs, from the Mac's sys/unistd.h.
const pcExtendedSecurity = 13

// KeepsACLs reports whether the filesystem of the folder at path keeps
// ACLs, as its pathconf says.
func KeepsACLs(path string) (bool, error) {
	n, err := unix.Pathconf(path, pcExtendedSecurity)
	if err != nil {
		return false, err
	}
	return n == 1, nil
}
