package podman

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/szatmary/homestead/internal/workload"
)

// listSecrets is the command that lists the account's Podman secrets, as
// fakePodman shows it.
const listSecrets = "podman secret ls --format {{.Name}}"

// createSecret is the command that makes podmanName, the Podman secret of
// the secret name, on e, as fakePodman shows it.
func createSecret(e *engine, podmanName, name string) string {
	return "podman secret create --driver shell --driver-opts lookup=" + testBinary + " secret-value --data-dir " + e.dataDir + " " + name +
		",store=cat >/dev/null,delete=true,list=true " + podmanName + " -"
}

// SyncSecrets makes each Podman secret wanted that is missing, with the
// shell driver, whose lookup asks this node's daemon for the value, given
// the secret's name, never a value, on its standard input; and removes each
// of Homestead's that is not wanted, leaving those it did not make, whatever
// Podman warns of first.
func TestSyncSecretsMakesAndRemoves(t *testing.T) {
	e := testEngine(t, t.TempDir(), nil)
	claim := workload.PodmanSecretName("mediaserver/CLAIM_TOKEN", "2")
	password := workload.PodmanSecretName("immich-server/DB_PASSWORD", "1")
	oldClaim := workload.PodmanSecretName("mediaserver/CLAIM_TOKEN", "1")
	f := &fakePodman{answers: map[string]answer{
		listSecrets: {"WARN[0000] \"/\" is not a shared mount\n" + password + "\n" + oldClaim + "\nhomestead-mine\npostgres-password\n", nil},
	}}
	e.run = f.run
	err := e.SyncSecrets(t.Context(), map[string]string{claim: "mediaserver/CLAIM_TOKEN", password: "immich-server/DB_PASSWORD"})
	if err != nil {
		t.Fatal(err)
	}
	create := createSecret(e, claim, "mediaserver/CLAIM_TOKEN")
	if want := []string{listSecrets, create, "podman secret rm " + oldClaim}; !slices.Equal(f.ran, want) {
		t.Errorf("ran\n%s\nwant\n%s", strings.Join(f.ran, "\n"), strings.Join(want, "\n"))
	}
	if want := map[string]string{create: "mediaserver/CLAIM_TOKEN"}; len(f.inputs) != 1 || f.inputs[create] != want[create] {
		t.Errorf("the commands' standard input was %q, want %q", f.inputs, want)
	}
}

// With none wanted, as a node leaves its cluster, every Podman secret of
// Homestead's goes.
func TestSyncSecretsWithNoneRemovesHomesteads(t *testing.T) {
	e := testEngine(t, t.TempDir(), nil)
	a, b := workload.PodmanSecretName("mediaserver/CLAIM_TOKEN", "1"), workload.PodmanSecretName("immich-server/DB_PASSWORD", "1")
	f := &fakePodman{answers: map[string]answer{listSecrets: {b + "\npostgres-password\n" + a + "\n", nil}}}
	e.run = f.run
	if err := e.SyncSecrets(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	rms := []string{"podman secret rm " + a, "podman secret rm " + b}
	slices.Sort(rms)
	if want := append([]string{listSecrets}, rms...); !slices.Equal(f.ran, want) {
		t.Errorf("ran\n%s\nwant\n%s", strings.Join(f.ran, "\n"), strings.Join(want, "\n"))
	}
}

// A secret SyncSecrets can't make or remove is an error, naming the Podman
// secret, the secret it is for, and Podman's last line; it goes on past it.
// One it can't list is an error alone: it then changes nothing.
func TestSyncSecretsFailures(t *testing.T) {
	e := testEngine(t, t.TempDir(), nil)
	claim := workload.PodmanSecretName("mediaserver/CLAIM_TOKEN", "2")
	password := workload.PodmanSecretName("immich-server/DB_PASSWORD", "1")
	oldClaim := workload.PodmanSecretName("mediaserver/CLAIM_TOKEN", "1")
	f := &fakePodman{answers: map[string]answer{
		listSecrets: {oldClaim + "\n", nil},
		createSecret(e, claim, "mediaserver/CLAIM_TOKEN"):      {"Error: creating secret: disk full\n", errors.New("exit status 125")},
		createSecret(e, password, "immich-server/DB_PASSWORD"): {"", errors.New("exit status 125")},
		"podman secret rm " + oldClaim:                         {"Error: no such secret\n", errors.New("exit status 125")},
	}}
	e.run = f.run
	err := e.SyncSecrets(t.Context(), map[string]string{claim: "mediaserver/CLAIM_TOKEN", password: "immich-server/DB_PASSWORD"})
	for _, want := range []string{
		"make the Podman secret " + claim + ", for mediaserver/CLAIM_TOKEN: Error: creating secret: disk full",
		"make the Podman secret " + password + ", for immich-server/DB_PASSWORD: exit status 125",
		"remove the Podman secret " + oldClaim + ": Error: no such secret",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("SyncSecrets = %v, want an error saying %q", err, want)
		}
	}

	f = &fakePodman{answers: map[string]answer{listSecrets: {"Error: cannot connect to Podman\n", errors.New("exit status 125")}}}
	e.run = f.run
	err = e.SyncSecrets(t.Context(), map[string]string{claim: "mediaserver/CLAIM_TOKEN"})
	if err == nil || err.Error() != "list the Podman secrets: Error: cannot connect to Podman" {
		t.Errorf("SyncSecrets = %v, want the listing's error", err)
	}
	if want := []string{listSecrets}; !slices.Equal(f.ran, want) {
		t.Errorf("ran %q, want %q", f.ran, want)
	}
}

// The lookup is run through a shell, and its options are separated by
// commas: a path of this program or of the data directory that holds a
// comma or white space is an error, naming it, and so is a secret's name
// that the rule of names refuses; nothing is run.
func TestSyncSecretsRefusesWhatTheLookupCannotHold(t *testing.T) {
	podmanName := workload.PodmanSecretName("mediaserver/CLAIM_TOKEN", "1")
	for _, tc := range []struct {
		name         string
		change       func(e *engine)
		secret, want string
	}{
		{"a comma in the program's path", func(e *engine) { e.binary = "/opt/home,stead/homestead" }, "mediaserver/CLAIM_TOKEN", `"/opt/home,stead/homestead"`},
		{"a space in the program's path", func(e *engine) { e.binary = "/opt/home stead/homestead" }, "mediaserver/CLAIM_TOKEN", `"/opt/home stead/homestead"`},
		{"a comma in the data directory", func(e *engine) { e.dataDir = "/srv/home,stead" }, "mediaserver/CLAIM_TOKEN", `"/srv/home,stead"`},
		{"a tab in the data directory", func(e *engine) { e.dataDir = "/srv/home\tstead" }, "mediaserver/CLAIM_TOKEN", `"/srv/home\tstead"`},
		{"a newline in the data directory", func(e *engine) { e.dataDir = "/srv/home\nstead" }, "mediaserver/CLAIM_TOKEN", `"/srv/home\nstead"`},
		{"a secret's name the rule refuses", func(*engine) {}, "mediaserver/CLAIM_TOKEN;true", `"mediaserver/CLAIM_TOKEN;true"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := testEngine(t, t.TempDir(), nil)
			tc.change(e)
			f := &fakePodman{}
			e.run = f.run
			err := e.SyncSecrets(t.Context(), map[string]string{podmanName: tc.secret})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("SyncSecrets = %v, want an error naming %s", err, tc.want)
			}
			if len(f.ran) != 0 {
				t.Errorf("ran %q, want nothing", f.ran)
			}
		})
	}
}
