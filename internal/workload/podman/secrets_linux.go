package podman

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/szatmary/homestead/internal/secretname"
)

// homesteadSecret matches the name of a Podman secret that Homestead made
// (workload.PodmanSecretName), the only ones SyncSecrets removes.
var homesteadSecret = regexp.MustCompile(`^homestead-[0-9a-f]{32}$`)

// SyncSecrets makes the account's Podman secrets those of wanted, by Podman
// name, the secret each is for: it makes each that is missing, with the
// shell driver (shellDriverOpts), giving Podman the secret's name, never its
// value; and removes each that Homestead made (homesteadSecret) that wanted
// lacks. It goes on past a secret it can't make or remove, and returns every
// error, joined, each with Podman's last line. It runs nothing if this
// program's path or the data directory's could not stand in the lookup
// (checkUnitPath), or a secret's name breaks the rule of names
// (secretname.Check): the lookup is run through a shell.
func (e *engine) SyncSecrets(ctx context.Context, wanted map[string]string) error {
	if err := checkUnitPath("the homestead program", e.binary); err != nil {
		return err
	}
	if err := checkUnitPath("the data directory", e.dataDir); err != nil {
		return err
	}
	for _, name := range wanted {
		if err := secretname.Check(name); err != nil {
			return err
		}
	}
	out, err := e.run(ctx, nil, e.podmanPath, "secret", "ls", "--format", "{{.Name}}")
	if err != nil {
		return fmt.Errorf("list the Podman secrets: %s", lastLine(out, err))
	}
	have := map[string]bool{}
	for line := range strings.Lines(string(out)) {
		have[strings.TrimSpace(line)] = true
	}
	var errs []error
	for _, podmanName := range slices.Sorted(maps.Keys(wanted)) {
		if have[podmanName] {
			continue
		}
		name := wanted[podmanName]
		out, err := e.run(ctx, []byte(name), e.podmanPath, "secret", "create", "--driver", "shell", "--driver-opts", e.shellDriverOpts(name), podmanName, "-")
		if err != nil {
			errs = append(errs, fmt.Errorf("make the Podman secret %s, for %s: %s", podmanName, name, lastLine(out, err)))
		}
	}
	for _, podmanName := range slices.Sorted(maps.Keys(have)) {
		if _, ok := wanted[podmanName]; ok || !homesteadSecret.MatchString(podmanName) {
			continue
		}
		if err := e.podman(ctx, "secret", "rm", podmanName); err != nil {
			errs = append(errs, fmt.Errorf("remove the Podman secret %s: %w", podmanName, err))
		}
	}
	return errors.Join(errs...)
}

// shellDriverOpts are the options of the shell driver for the Podman secret
// of the secret name. Its lookup, which Podman runs through a shell at each
// start of a container that names the secret, asks this node's daemon for
// the value and prints it (homestead secret-value). Its store discards what
// the create gives it, the secret's name, so Podman keeps no value; its
// delete and list do nothing. The options are separated by commas, and the
// lookup's words by white space, which neither path nor name holds.
func (e *engine) shellDriverOpts(name string) string {
	return "lookup=" + e.binary + " secret-value --data-dir " + e.dataDir + " " + name + ",store=cat >/dev/null,delete=true,list=true"
}
