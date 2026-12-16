package podman

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const accountName, accountUID = "homestead", "998"

// writeRoot writes a file at path under the fake root.
func writeRoot(t *testing.T, root, path, content string) {
	t.Helper()
	full := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// accountEngine is an engine run by a set-up account in a fake root: ranges
// and passwd are what the files hold, the home is the data directory.
func accountEngine(t *testing.T) *engine {
	t.Helper()
	e := testEngine(t, t.TempDir(), nil)
	e.euid, e.account, e.accountUID = 998, accountName, accountUID
	writeRoot(t, e.root, "/etc/subuid", "homestead:100000:4194304\n")
	writeRoot(t, e.root, "/etc/subgid", "homestead:100000:4194304\n")
	writeRoot(t, e.root, "/etc/passwd", "root:x:0:0:root:/root:/bin/bash\nhomestead:x:998:998::"+e.dataDir+":/usr/sbin/nologin\n")
	writeRoot(t, e.root, "/etc/group", "root:x:0:\nhomestead:x:998:\n")
	return e
}

func TestAccountCheck(t *testing.T) {
	const addSubIDs = "add 4,194,304 to /etc/subuid and /etc/subgid"
	// DATA in wantFound and wantFix is the engine's data directory.
	for _, tc := range []struct {
		name      string
		setup     func(e *engine)
		wantOK    bool
		wantFound string
		wantFix   string
	}{
		{"set up", func(*engine) {}, true, "homestead", ""},
		{"root", func(e *engine) { e.euid = 0 }, false,
			"runs as root", "sudo homestead install"},
		{"65,536 sub-IDs", func(e *engine) {
			writeRoot(t, e.root, "/etc/subuid", "homestead:100000:65536\n")
		}, false, "65,536 sub-IDs, needs 4,194,304", addSubIDs},
		{"the smaller file says", func(e *engine) {
			writeRoot(t, e.root, "/etc/subuid", "homestead:100000:100000\n")
			writeRoot(t, e.root, "/etc/subgid", "homestead:100000:1000\n")
		}, false, "1,000 sub-IDs, needs 4,194,304", addSubIDs},
		{"no sub-IDs", func(e *engine) {
			writeRoot(t, e.root, "/etc/subuid", "other:100000:4194304\n")
		}, false, "no sub-IDs", addSubIDs},
		{"no sub-ID file", func(e *engine) {
			if err := os.Remove(filepath.Join(e.root, "/etc/subgid")); err != nil {
				t.Fatal(err)
			}
		}, false, "no sub-IDs", addSubIDs},
		{"a line of its own that is not a range", func(e *engine) {
			writeRoot(t, e.root, "/etc/subgid", "homestead:100000:lots\n")
		}, false, `/etc/subgid line 1 has the count "lots", not a number`, "correct /etc/subgid"},
		{"another account's line that is not a range", func(e *engine) {
			writeRoot(t, e.root, "/etc/subuid", "other:1:2:3\nhomestead:100000:4194304\n")
		}, true, "homestead", ""},
		{"two lines add up", func(e *engine) {
			writeRoot(t, e.root, "/etc/subuid", "homestead:100000:2097152\n# a comment\n\nhomestead:3000000:2097152\nother:9:9\n")
		}, true, "homestead", ""},
		{"by numeric UID", func(e *engine) {
			writeRoot(t, e.root, "/etc/subgid", "998:100000:4194304\n")
		}, true, "homestead", ""},
		{"home is elsewhere", func(e *engine) {
			writeRoot(t, e.root, "/etc/passwd", "homestead:x:998:998::/home/homestead:/usr/sbin/nologin\n")
		}, false, "home is /home/homestead, not DATA", "change the home from /home/homestead to DATA"},
		{"not in /etc/passwd", func(e *engine) {
			writeRoot(t, e.root, "/etc/passwd", "root:x:0:0:root:/root:/bin/bash\n")
		}, false, "homestead is not in /etc/passwd", "correct /etc/passwd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := accountEngine(t)
			tc.setup(e)
			c := e.accountCheck()
			wantFound, wantFix := strings.ReplaceAll(tc.wantFound, "DATA", e.dataDir), strings.ReplaceAll(tc.wantFix, "DATA", e.dataDir)
			if c.Name != "Account" || c.OK != tc.wantOK || c.Found != wantFound || c.Fix != wantFix {
				t.Errorf("accountCheck = %+v, want OK %v, Found %q, Fix %q", c, tc.wantOK, wantFound, wantFix)
			}
		})
	}
}

func TestStartsAtBootCheck(t *testing.T) {
	e := accountEngine(t)
	c := e.startsAtBootCheck()
	if c.Name != "Starts at boot" || c.OK || c.Found != "no" || c.Fix != "sudo homestead install" {
		t.Errorf("startsAtBootCheck without the file = %+v", c)
	}
	writeRoot(t, e.root, "/var/lib/systemd/linger/homestead", "")
	if c := e.startsAtBootCheck(); !c.OK || c.Found != "yes" {
		t.Errorf("startsAtBootCheck with the file = %+v, want OK", c)
	}
}

func TestUserNamespacesCheck(t *testing.T) {
	var ran []string
	e := accountEngine(t)
	e.run = func(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
		ran = append(ran, name)
		ran = append(ran, args...)
		return nil, nil
	}
	if c := e.userNamespacesCheck(context.Background()); c.Name != "User namespaces" || !c.OK {
		t.Errorf("a working podman unshare = %+v, want OK", c)
	}
	if want := []string{"podman", "unshare", "cat", "/proc/self/gid_map"}; !slices.Equal(ran, want) {
		t.Errorf("ran %v, want %v", ran, want)
	}

	// Podman prints warnings before its error, and ends with the error.
	const found = "Error: cannot clone: Operation not permitted"
	failing := func(e *engine) {
		e.run = func(context.Context, []byte, string, ...string) ([]byte, error) {
			return []byte("WARN[0000] \"/\" is not a shared mount\n" + found + "\n\n"), errors.New("exit status 125")
		}
	}
	hasUidmap := func(string) (string, error) { return "/usr/bin/newuidmap", nil }
	noUidmap := func(string) (string, error) { return "", errors.New("not found") }
	const debian13 = "ID=debian\nVERSION_ID=\"13\"\n"
	for _, tc := range []struct {
		name  string
		setup func(e *engine)
		found string
		fix   string
	}{
		{"newuidmap missing on a system fix knows", func(e *engine) {
			e.lookPath = noUidmap
			writeRoot(t, e.root, "/etc/os-release", debian13)
		}, found, "sudo homestead fix"},
		{"newuidmap missing elsewhere", func(e *engine) {
			e.lookPath = noUidmap
			writeRoot(t, e.root, "/etc/os-release", "ID=arch\n")
		}, found, "install newuidmap"},
		{"turned off", func(e *engine) {
			e.lookPath = hasUidmap
			writeRoot(t, e.root, "/proc/sys/user/max_user_namespaces", "0\n")
		}, found, "set user.max_user_namespaces above 0; every account gets them"},
		{"the kernel has none", func(e *engine) { e.lookPath = hasUidmap }, found, "kernel has no user namespaces"},
		{"the limit is unreadable", func(e *engine) {
			e.lookPath = hasUidmap
			if err := os.MkdirAll(e.rootPath("/proc/sys/user/max_user_namespaces"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, found, "can't read max_user_namespaces: "},
		{"AppArmor", func(e *engine) {
			e.lookPath = hasUidmap
			writeRoot(t, e.root, "/proc/sys/user/max_user_namespaces", "31000\n")
		}, found, "Ubuntu's AppArmor may block Podman: see its podman profile"},
		{"podman is not installed", func(e *engine) {
			e.run = func(context.Context, []byte, string, ...string) ([]byte, error) {
				return nil, &exec.Error{Name: "podman", Err: exec.ErrNotFound}
			}
			e.podmanPath = "homestead-no-such-podman"
			writeRoot(t, e.root, "/etc/os-release", debian13)
		}, "needs Podman", "sudo homestead fix"},
		{"podman is not installed elsewhere", func(e *engine) {
			e.run = func(context.Context, []byte, string, ...string) ([]byte, error) {
				return nil, &exec.Error{Name: "podman", Err: exec.ErrNotFound}
			}
			e.podmanPath = "homestead-no-such-podman"
		}, "needs Podman", "install Podman 4.9 or later"},
		{"runs as root", func(e *engine) {
			e.euid = 0
			e.lookPath = hasUidmap
		}, "runs as root", "sudo homestead install"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := accountEngine(t)
			failing(e)
			tc.setup(e)
			c := e.userNamespacesCheck(context.Background())
			if c.OK || c.Found != tc.found || !strings.HasPrefix(c.Fix, tc.fix) || (!strings.HasSuffix(tc.fix, ": ") && c.Fix != tc.fix) {
				t.Errorf("userNamespacesCheck = %+v, want Found %q, Fix %q", c, tc.found, tc.fix)
			}
		})
	}

	// Without output, Found is the error.
	e = accountEngine(t)
	e.run = func(context.Context, []byte, string, ...string) ([]byte, error) {
		return nil, errors.New("exit status 125")
	}
	e.lookPath = hasUidmap
	if c := e.userNamespacesCheck(context.Background()); c.Found != "exit status 125" {
		t.Errorf("Found = %q, want the error", c.Found)
	}
}

// gidMap is what podman unshare cat /proc/self/gid_map says for an account
// whose /etc/subgid gives it the device group, 990, after its range: a
// warning, then the account's namespace's map, where 990 is 4194305.
const gidMap = "WARN[0000] \"/\" is not a shared mount\n" +
	"         0        998          1\n" +
	"         1     100000    4194304\n" +
	"   4194305        990          1\n"

// The check keeps the device group's ID in the account's namespace, and the
// placeholder that holds it there; 0 where the namespace doesn't map the
// group, or there is no group.
func TestUserNamespacesReadsH(t *testing.T) {
	for _, tc := range []struct {
		name, group string
		want        uint32
	}{
		{"mapped", "homestead-devices:x:990:\n", 4194305},
		{"not in the account's map", "homestead-devices:x:991:\n", 0},
		{"no group", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := accountEngine(t)
			writeRoot(t, e.root, "/etc/group", "root:x:0:\n"+tc.group)
			var ran []string
			e.run = func(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
				ran = append(ran, strings.Join(append([]string{name}, args...), " "))
				if args[0] == "unshare" {
					return []byte(gidMap), nil
				}
				return []byte("4194305\n"), nil // the placeholder holds it already
			}
			e.h.Store(7)
			if c := e.userNamespacesCheck(t.Context()); !c.OK || c.Found != "allowed" {
				t.Errorf("userNamespacesCheck = %+v, want OK, allowed", c)
			}
			if got := e.h.Load(); got != tc.want {
				t.Errorf("h = %d, want %d", got, tc.want)
			}
			want := []string{"podman unshare cat /proc/self/gid_map"}
			if tc.want != 0 {
				want = append(want, `podman container inspect --format {{index .Config.Labels "homestead.hold"}} homestead-devices-hold`)
			}
			if !slices.Equal(ran, want) {
				t.Errorf("ran %q, want %q", ran, want)
			}
		})
	}
}
