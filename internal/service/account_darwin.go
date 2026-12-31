package service

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Account is the account that runs the daemon: with root, the one account
// that may run homestead-fix.
const Account = macAccount

const (
	// First and last of the user and group IDs that Install picks the
	// account's from: below those of the people's accounts, 501 and up, and
	// above those macOS keeps for itself.
	firstAccountID = 200
	lastAccountID  = 499

	// macShell is the account's shell: it cannot log in.
	macShell = "/usr/bin/false"

	// noRecord is dscl's exit status for an account that isn't there: 56,
	// eDSRecordNotFound. Any other failure doesn't tell whether it is.
	noRecord = 56
)

// dscl runs dscl on the local directory with args, and returns what it printed.
func (h Host) dscl(ctx context.Context, args ...string) (string, error) {
	out, err := h.Run(ctx, "dscl", append([]string{"."}, args...)...)
	return string(out), err
}

// readAccount returns the value of the account's attribute attr, which dscl
// prints after "attr:", on the same line, or on the next for a value with a
// space.
func (h Host) readAccount(ctx context.Context, attr string) (string, error) {
	out, err := h.dscl(ctx, "-read", "/Users/"+macAccount, attr)
	if err != nil {
		return "", fmt.Errorf("service: read the %s of %s: %w: %s", attr, macAccount, err, strings.TrimSpace(out))
	}
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(out), attr+":")), nil
}

// ensureAccount makes the _homestead account and its group, with its home in
// dataDir, unless it exists. An account of that name with a login shell is
// not Install's, and is refused; so is one with another home, as on Linux.
func ensureAccount(ctx context.Context, h Host, dataDir string) error {
	out, err := h.dscl(ctx, "-read", "/Users/"+macAccount, "UniqueID")
	if err != nil {
		if exit, ok := errors.AsType[exitError](err); !ok || exit.ExitCode() != noRecord {
			return fmt.Errorf("service: look for the %s account: %w: %s", macAccount, err, strings.TrimSpace(out))
		}
	} else {
		shell, err := h.readAccount(ctx, "UserShell")
		if err != nil {
			return err
		}
		if shell != macShell {
			return fmt.Errorf("service: an account named %s exists that homestead install didn't make (shell %s): remove or rename it", macAccount, shell)
		}
		home, err := h.readAccount(ctx, "NFSHomeDirectory")
		if err != nil {
			return err
		}
		return checkHome(macAccount, home, dataDir)
	}
	id, err := freeID(ctx, h)
	if err != nil {
		return err
	}
	n := strconv.Itoa(id)
	group, user := "/Groups/"+macAccount, "/Users/"+macAccount
	for _, args := range [][]string{
		{"-create", group},
		{"-create", group, "PrimaryGroupID", n},
		{"-create", group, "RealName", "Homestead"},
		{"-create", user},
		{"-create", user, "UniqueID", n},
		{"-create", user, "PrimaryGroupID", n},
		{"-create", user, "UserShell", macShell},
		{"-create", user, "NFSHomeDirectory", dataDir},
		{"-create", user, "RealName", "Homestead"},
		{"-create", user, "IsHidden", "1"},
		{"-create", user, "Password", "*"},
	} {
		if out, err := h.dscl(ctx, args...); err != nil {
			return fmt.Errorf("service: dscl . %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(out))
		}
	}
	return nil
}

// freeID returns the lowest number from firstAccountID to lastAccountID that
// is no user's UniqueID and no group's PrimaryGroupID.
func freeID(ctx context.Context, h Host) (int, error) {
	taken := map[int]bool{}
	for _, list := range [][]string{{"/Users", "UniqueID"}, {"/Groups", "PrimaryGroupID"}} {
		out, err := h.dscl(ctx, "-list", list[0], list[1])
		if err != nil {
			return 0, fmt.Errorf("service: dscl . -list %s %s: %w: %s", list[0], list[1], err, strings.TrimSpace(out))
		}
		for line := range strings.SplitSeq(out, "\n") {
			if f := strings.Fields(line); len(f) == 2 {
				if id, err := strconv.Atoi(f[1]); err == nil {
					taken[id] = true
				}
			}
		}
	}
	for id := firstAccountID; id <= lastAccountID; id++ {
		if !taken[id] {
			return id, nil
		}
	}
	return 0, fmt.Errorf("service: every user and group ID from %d to %d is taken", firstAccountID, lastAccountID)
}
