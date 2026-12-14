package main

import (
	"errors"
	"fmt"

	"github.com/szatmary/homestead/internal/service"
)

// The refusals of start's first two checks, which main prints after
// "homestead-fix: ".
var (
	errNotSetuid  = errors.New("not setuid root")
	errNotAccount = errors.New("not the homestead account")
)

// environ is the whole environment the helper runs in, and that the
// commands it runs inherit: none of its caller's.
var environ = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root", "LANG=C"}

// process is the helper's own process, as start reads and changes it: the
// system's (system), or a test's.
type process interface {
	Geteuid() int
	Getuid() int
	// AccountUID returns the user ID of service.Account, the account the
	// daemon runs as.
	AccountUID() (int, error)
	// BecomeRoot sets the real, effective and saved group IDs, and then
	// user IDs, to 0.
	BecomeRoot() error
	// DropInherited drops what the caller passed on to the process that
	// the commands it runs would inherit in turn: its groups, session and
	// terminal, resource limits, OOM score and open descriptors.
	DropInherited() error
	// SetEnviron replaces the whole environment with env, each KEY=value.
	SetEnviron(env []string) error
	Chdir(dir string) error
	Umask(mask int)
	// NullStdin points standard input at /dev/null.
	NullStdin() error
}

// start makes p, the helper's process, run as full root in a fixed state,
// before it does anything else, or refuses, in this order:
//   - unless its effective user ID is 0: it is not setuid root;
//   - unless its real user ID is 0 or the daemon account's: the file's mode
//     lets only root and the account's group start it, and this is the
//     second check;
//   - it sets the real, effective and saved group and user IDs to 0, so
//     that the commands it runs are full root;
//   - it drops what its caller passed on to the process, beyond the
//     environment, folder, umask and stdin that follow (inherited.go);
//   - it replaces the environment with environ, so that nothing of its
//     caller's, as LD_PRELOAD, PATH or GODEBUG, changes what it runs;
//   - it moves to /, sets the umask to 022, and points stdin at /dev/null;
//   - it refuses any argument in args.
func start(args []string, p process) error {
	if p.Geteuid() != 0 {
		return errNotSetuid
	}
	if uid := p.Getuid(); uid != 0 {
		account, err := p.AccountUID()
		if err != nil {
			return fmt.Errorf("find the %s account: %w", service.Account, err)
		}
		if uid != account {
			return errNotAccount
		}
	}
	if err := p.BecomeRoot(); err != nil {
		return fmt.Errorf("become root: %w", err)
	}
	if err := p.DropInherited(); err != nil {
		return err
	}
	if err := p.SetEnviron(environ); err != nil {
		return fmt.Errorf("set the environment: %w", err)
	}
	if err := p.Chdir("/"); err != nil {
		return fmt.Errorf("move to /: %w", err)
	}
	p.Umask(0o022)
	if err := p.NullStdin(); err != nil {
		return fmt.Errorf("point stdin at /dev/null: %w", err)
	}
	if len(args) > 0 {
		return fmt.Errorf("takes no argument, and was given %q", args[0])
	}
	return nil
}
