package rootfix

import (
	"slices"
	"strings"
	"testing"

	"github.com/szatmary/homestead/internal/doctor"
)

// The fix never opens up a system folder, one inside one, or / that holds
// them; any other folder it may.
func TestSystemFolder(t *testing.T) {
	for _, path := range []string{"/", "/etc", "/etc/ssl", "/usr", "/usr/local/media", "/bin", "/sbin", "/lib", "/lib64", "/libx32/x", "/boot", "/root", "/var", "/var/lib/media", "/proc", "/private/var/db"} {
		if !SystemFolder(path) {
			t.Errorf("SystemFolder(%s) = false, want true", path)
		}
	}
	for _, path := range []string{"/srv/media", "/home/media", "/mnt/disk", "/etcetera", "/Volumes/Photos", "/data/var"} {
		if SystemFolder(path) {
			t.Errorf("SystemFolder(%s) = true, want false", path)
		}
	}
}

// On Linux the fix gives the homestead account read and write on the
// folder and all in it, and by default on what is made there, with the
// folder's owner and group the same, walking no symbolic link.
func TestLinuxShareCommands(t *testing.T) {
	got := commandLines(LinuxShareCommands("/srv/media", "homestead", "media", "users"))
	want := []string{
		"setfacl -R -P -m u:homestead:rwX /srv/media",
		"setfacl -R -P -d -m 'u:homestead:rwX,u:media:rwX,g:users:rwX' /srv/media",
	}
	if !slices.Equal(got, want) {
		t.Errorf("LinuxShareCommands = %q, want %q", got, want)
	}
}

// On a Mac the fix gives the account the daemon runs as read and write,
// inherited by what is made there.
func TestMacShareCommands(t *testing.T) {
	got := commandLines(MacShareCommands("/Volumes/Media", "_homestead"))
	want := []string{"chmod -R +a '_homestead allow read,write,append,execute,delete,delete_child,readattr,writeattr,readextattr,writeextattr,readsecurity,file_inherit,directory_inherit' /Volumes/Media"}
	if !slices.Equal(got, want) {
		t.Errorf("MacShareCommands = %q, want %q", got, want)
	}
}

func commandLines(commands [][]string) []string {
	out := make([]string, len(commands))
	for i, c := range commands {
		out[i] = doctor.CommandLine(c)
	}
	return out
}

// fakeMountinfo is /proc/self/mountinfo of a machine with a ZFS pool, tank,
// whose dataset tank/media has ACLs off, and tank/films on, a disk mounted
// at a folder with a space in its name, and a later mount hiding an
// earlier one at /mnt/disk.
const fakeMountinfo = `22 1 179:2 / / rw,noatime shared:1 - ext4 /dev/mmcblk0p2 rw
30 22 0:40 / /tank rw,relatime shared:12 - zfs tank rw,xattr,noacl
31 30 0:41 / /tank/media rw,relatime shared:13 - zfs tank/media rw,xattr,noacl
32 30 0:42 / /tank/films rw,relatime shared:14 - zfs tank/films rw,xattr,posixacl
33 22 8:1 / /srv/old\040disk rw,relatime shared:15 - ext4 /dev/sda1 rw
34 22 8:17 / /mnt/disk rw,relatime shared:16 - ext4 /dev/sdb1 rw
35 22 8:33 / /mnt/disk rw,relatime shared:17 master:3 - xfs /dev/sdc1 rw,attr2
`

// The mount that holds a folder is the one at the longest mount point
// above it, the last of those: a ZFS dataset with ACLs off is told from one
// with them on, by its options, and its name is its source.
func TestMountOf(t *testing.T) {
	for _, tc := range []struct {
		path           string
		point, typ     string
		source         string
		zfsWithoutACLs bool
	}{
		{"/tank/media/films", "/tank/media", "zfs", "tank/media", true},
		{"/tank/media", "/tank/media", "zfs", "tank/media", true},
		{"/tank/films", "/tank/films", "zfs", "tank/films", false},
		{"/tank/mediaX", "/tank", "zfs", "tank", true},
		{"/srv/old disk/photos", "/srv/old disk", "ext4", "/dev/sda1", false},
		{"/mnt/disk/media", "/mnt/disk", "xfs", "/dev/sdc1", false},
		{"/srv/media", "/", "ext4", "/dev/mmcblk0p2", false},
	} {
		m, err := MountOf([]byte(fakeMountinfo), tc.path)
		if err != nil || m.Point != tc.point || m.Type != tc.typ || m.Source != tc.source || m.ZFSWithoutACLs() != tc.zfsWithoutACLs {
			t.Errorf("MountOf(%s) = %+v (ZFS without ACLs %v), %v; want %s, %s, %s, %v", tc.path, m, m.ZFSWithoutACLs(), err, tc.point, tc.typ, tc.source, tc.zfsWithoutACLs)
		}
	}
	if got := strings.Join(ZFSACLCommand("tank/media"), " "); got != "zfs set acltype=posixacl tank/media" {
		t.Errorf("ZFSACLCommand = %q", got)
	}
}

// A mounts file the fix can't read is an error, not a guess.
func TestMountOfRefusesABadLine(t *testing.T) {
	for _, bad := range []string{"22 1 179:2 / / rw\n", `22 1 179:2 / /srv/a\04 rw - ext4 /dev/sda1 rw` + "\n", `22 1 179:2 / /srv/a\9x9 rw - ext4 /dev/sda1 rw` + "\n"} {
		if m, err := MountOf([]byte(bad), "/srv/a"); err == nil {
			t.Errorf("MountOf(%q) = %+v, want an error", bad, m)
		}
	}
}
