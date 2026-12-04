package service

import (
	"os"
	"runtime"
	"strings"
	"testing"
)

// These tests read the units' text alone: Install and Uninstall change the
// machine's services, and run only on a machine whose owner said so.

// unitTexts are the two units, each with its golden file and the data
// directory it is checked with: the default of its system
// (nodefiles.DefaultDir).
var unitTexts = []struct {
	goos    string
	text    func(binaryPath, dataDir string) string
	golden  string
	dataDir string
}{
	{"linux", systemdUnit, "testdata/homestead.service", "/var/lib/homestead"},
	{"darwin", launchdPlist, "testdata/org.homestead.daemon.plist", "/Library/Application Support/Homestead"},
}

// Each system's unit runs `homestead daemon --data-dir <dir>` as root, at
// boot, after the network is up, and again whenever it stops. unitFile is
// this system's.
func TestUnitFileContents(t *testing.T) {
	for _, c := range unitTexts {
		t.Run(c.goos, func(t *testing.T) {
			want, err := os.ReadFile(c.golden)
			if err != nil {
				t.Fatal(err)
			}
			if got := c.text("/usr/local/bin/homestead", c.dataDir); got != string(want) {
				t.Errorf("the %s unit is\n%s\nwant %s:\n%s", c.goos, got, c.golden, want)
			}
			if c.goos == runtime.GOOS {
				if got := unitFile("/usr/local/bin/homestead", c.dataDir); got != string(want) {
					t.Errorf("unitFile on %s is\n%s\nwant %s:\n%s", runtime.GOOS, got, c.golden, want)
				}
			}
		})
	}
}

// A path that systemd or a plist would read otherwise is written so that
// each reads it as it is: systemd's specifiers and variables escaped, and a
// path with a space quoted; a plist's XML escaped.
func TestUnitFileQuotesPaths(t *testing.T) {
	binary, dataDir := `/opt/my "tools"/homestead`, `/srv/100%/$HOME&<data>\`
	for _, c := range []struct {
		goos string
		text func(binaryPath, dataDir string) string
		want string
	}{
		{"linux", systemdUnit, `ExecStart="/opt/my \"tools\"/homestead" daemon --data-dir "/srv/100%%/$$HOME&<data>\\"` + "\n"},
		{"darwin", launchdPlist, "\t\t<string>/opt/my &#34;tools&#34;/homestead</string>\n\t\t<string>daemon</string>\n\t\t<string>--data-dir</string>\n\t\t<string>/srv/100%/$HOME&amp;&lt;data&gt;\\</string>\n"},
	} {
		if got := c.text(binary, dataDir); !strings.Contains(got, c.want) {
			t.Errorf("the %s unit for %q and %q is\n%s\nwant it to hold\n%s", c.goos, binary, dataDir, got, c.want)
		}
	}
}

// On macOS, newsyslog rotates the daemon's log, which launchd writes, at
// 10 MiB, and keeps five old ones, uncompressed; it signals no process.
func TestNewsyslogEntryContents(t *testing.T) {
	const golden = "testdata/org.homestead.daemon.newsyslog.conf"
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got := newsyslogEntry(); got != string(want) {
		t.Errorf("the newsyslog entry is\n%s\nwant %s:\n%s", got, golden, want)
	}
	if !strings.Contains(launchdPlist("/usr/local/bin/homestead", "/var/lib/homestead"), "<string>"+logPath+"</string>") {
		t.Errorf("the launchd daemon does not write its output to %s, which the newsyslog entry rotates", logPath)
	}
}
