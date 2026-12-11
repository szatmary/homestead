package podman

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
	return e
}

func TestAccountCheck(t *testing.T) {
	const fix = "sudo homestead install"
	for _, tc := range []struct {
		name      string
		setup     func(e *engine)
		wantOK    bool
		wantFound string
		wantFix   string
	}{
		{"set up", func(*engine) {}, true, "homestead", ""},
		{"root", func(e *engine) { e.euid = 0 }, false,
			"runs as root", fix},
		{"65,536 sub-IDs", func(e *engine) {
			writeRoot(t, e.root, "/etc/subuid", "homestead:100000:65536\n")
		}, false, "65,536 sub-IDs, needs 4,194,304", fix},
		{"the smaller file says", func(e *engine) {
			writeRoot(t, e.root, "/etc/subuid", "homestead:100000:100000\n")
			writeRoot(t, e.root, "/etc/subgid", "homestead:100000:1000\n")
		}, false, "1,000 sub-IDs, needs 4,194,304", fix},
		{"no sub-IDs", func(e *engine) {
			writeRoot(t, e.root, "/etc/subuid", "other:100000:4194304\n")
		}, false, "no sub-IDs", fix},
		{"no sub-ID file", func(e *engine) {
			if err := os.Remove(filepath.Join(e.root, "/etc/subgid")); err != nil {
				t.Fatal(err)
			}
		}, false, "no sub-IDs", fix},
		{"two lines add up", func(e *engine) {
			writeRoot(t, e.root, "/etc/subuid", "homestead:100000:2097152\n# a comment\n\nhomestead:3000000:2097152\nother:9:9\n")
		}, true, "homestead", ""},
		{"by numeric UID", func(e *engine) {
			writeRoot(t, e.root, "/etc/subgid", "998:100000:4194304\n")
		}, true, "homestead", ""},
		{"home is elsewhere", func(e *engine) {
			writeRoot(t, e.root, "/etc/passwd", "homestead:x:998:998::/home/homestead:/usr/sbin/nologin\n")
		}, false, "home is /home/homestead, not ", fix},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := accountEngine(t)
			tc.setup(e)
			c := e.accountCheck()
			wantFound := tc.wantFound
			if tc.name == "home is elsewhere" {
				wantFound += e.dataDir
			}
			if c.Name != "Account" || c.OK != tc.wantOK || c.Found != wantFound || c.Fix != tc.wantFix {
				t.Errorf("accountCheck = %+v, want OK %v, Found %q, Fix %q", c, tc.wantOK, wantFound, tc.wantFix)
			}
		})
	}
}

func TestLingerCheck(t *testing.T) {
	e := accountEngine(t)
	c := e.lingerCheck()
	if c.Name != "Linger" || c.OK || c.Found != "off" || c.Fix != "sudo homestead install" {
		t.Errorf("lingerCheck without the file = %+v", c)
	}
	writeRoot(t, e.root, "/var/lib/systemd/linger/homestead", "")
	if c := e.lingerCheck(); !c.OK || c.Found != "on" {
		t.Errorf("lingerCheck with the file = %+v, want OK", c)
	}
}

func TestUserNamespacesCheck(t *testing.T) {
	var ran []string
	e := accountEngine(t)
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		ran = append(ran, name)
		ran = append(ran, args...)
		return nil, nil
	}
	if c := e.userNamespacesCheck(context.Background()); c.Name != "User namespaces" || !c.OK {
		t.Errorf("a working podman unshare = %+v, want OK", c)
	}
	if want := []string{"podman", "unshare", "true"}; len(ran) != 3 || ran[0] != want[0] || ran[1] != want[1] || ran[2] != want[2] {
		t.Errorf("ran %v, want %v", ran, want)
	}

	fail := func(e *engine) {
		e.run = func(context.Context, string, ...string) ([]byte, error) {
			return []byte("cannot clone: Operation not permitted\nmore\n"), errors.New("exit status 125")
		}
	}
	const found = "cannot clone: Operation not permitted"
	for _, tc := range []struct {
		name  string
		setup func(e *engine)
		fix   string
	}{
		{"newuidmap missing", func(e *engine) {
			e.lookPath = func(string) (string, error) { return "", errors.New("not found") }
		}, "sudo homestead fix"},
		{"turned off", func(e *engine) {
			e.lookPath = func(string) (string, error) { return "/usr/bin/newuidmap", nil }
			writeRoot(t, e.root, "/proc/sys/user/max_user_namespaces", "0\n")
		}, "set user.max_user_namespaces above 0; every account gets them"},
		{"AppArmor", func(e *engine) {
			e.lookPath = func(string) (string, error) { return "/usr/bin/newuidmap", nil }
			writeRoot(t, e.root, "/proc/sys/user/max_user_namespaces", "31000\n")
		}, "Ubuntu's AppArmor may block Podman: see its podman profile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := accountEngine(t)
			fail(e)
			tc.setup(e)
			c := e.userNamespacesCheck(context.Background())
			if c.OK || c.Found != found || c.Fix != tc.fix {
				t.Errorf("userNamespacesCheck = %+v, want Found %q, Fix %q", c, found, tc.fix)
			}
		})
	}
}
