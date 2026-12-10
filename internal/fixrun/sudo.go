package fixrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
)

// passwordRequired is what sudo -n says, in the C locale, when it needs a
// password.
const passwordRequired = "a password is required"

// passwordRefusals are what sudo -S says, in the C locale, when it refuses
// a password: "Sorry, try again." after each wrong one, and, as it gives
// up, "N incorrect password attempt(s)".
var passwordRefusals = []string{"Sorry, try again.", "incorrect password attempt"}

// invocation is how a run's commands run: each after prefix, which is sudo
// and its options when the daemon is not root, with stdin, the password
// for sudo -S, as its standard input. A command's standard input is
// otherwise empty.
type invocation struct {
	prefix []string
	stdin  string
}

// settle finds how this node runs a fix's commands, by its Account: as they
// are as root; otherwise with sudo -n if sudo needs no password, or with
// sudo -S and password if sudo takes it. prevented is the outcome that
// keeps the run from starting, PasswordNeeded or PasswordRefused; 0 when it
// may start.
func (r *Runner) settle(ctx context.Context, password string) (inv invocation, prevented Outcome, err error) {
	a := r.cfg.Account
	if a.Root {
		return invocation{}, 0, nil
	}
	if a.Sudo == "" {
		return invocation{}, 0, &refusal{fmt.Sprintf("this node's Homestead runs as %s, which is not root, and the node has no sudo", a.Name)}
	}
	needed, err := r.sudoNeedsPassword(ctx)
	switch {
	case err != nil:
		return invocation{}, 0, err
	case !needed:
		return invocation{prefix: []string{a.Sudo, "-n", "--"}}, 0, nil
	case password == "":
		return invocation{}, PasswordNeeded, nil
	case strings.ContainsAny(password, "\r\n"):
		// sudo -S reads a password up to a line break, and leaves the rest
		// to the command.
		return invocation{}, 0, &refusal{"a password for sudo cannot hold a line break"}
	}
	stdin := password + "\n"
	took, err := r.sudoTakes(ctx, stdin)
	switch {
	case err != nil:
		return invocation{}, 0, err
	case !took:
		return invocation{}, PasswordRefused, nil
	}
	return invocation{prefix: []string{a.Sudo, "-S", "-k", "-p", "", "--"}, stdin: stdin}, 0, nil
}

// sudoNeedsPassword runs sudo -n true, which fails saying "a password is
// required" if sudo needs one. Any other failure is an error, with what
// sudo said.
func (r *Runner) sudoNeedsPassword(ctx context.Context) (bool, error) {
	err := r.probeSudo(ctx, "ask sudo whether it needs a password", "", "-n", "true")
	if err == nil {
		return false, nil
	}
	if answer, ok := errors.AsType[*sudoAnswer](err); ok && strings.Contains(answer.said, passwordRequired) {
		return true, nil
	}
	return false, err
}

// sudoTakes reports whether sudo takes the password stdin holds, running
//
//	sudo -S -k -p '' true
//
// -k has sudo ignore any credentials it keeps, so that it asks for the
// password, and the empty -p asks with no prompt. sudo refuses the password
// when it says so (passwordRefusals). Any other failure, such as an account
// that is not in the sudoers file, is an error, with what sudo said: sudo
// never echoes the password.
func (r *Runner) sudoTakes(ctx context.Context, stdin string) (bool, error) {
	err := r.probeSudo(ctx, "check the password with sudo", stdin, "-S", "-k", "-p", "", "true")
	if err == nil {
		return true, nil
	}
	if answer, ok := errors.AsType[*sudoAnswer](err); ok && answer.refusesPassword() {
		return false, nil
	}
	return false, err
}

// probeSudo runs sudo with args, to what, with stdin as its standard input.
// It runs in the C locale, so that sudo says what it says in English. It
// returns nil if sudo succeeded, and a *sudoAnswer if it exited with
// another status. Any other error is sudo not running, or ctx ending.
func (r *Runner) probeSudo(ctx context.Context, what, stdin string, args ...string) error {
	cmd := exec.CommandContext(ctx, r.cfg.Account.Sudo, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	exit, isExit := errors.AsType[*exec.ExitError](err)
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return fmt.Errorf("%s: %w", what, ctx.Err())
	case isExit && exit.Exited():
		return &sudoAnswer{what: what, exit: exit, said: strings.TrimSpace(stderr.String())}
	}
	return fmt.Errorf("%s: %w", what, err)
}

// sudoAnswer is sudo, run as a probe, exiting with a failure status, and
// what it said on its standard error.
type sudoAnswer struct {
	what string // what the probe was for
	exit *exec.ExitError
	said string
}

func (a *sudoAnswer) Error() string {
	if a.said == "" {
		return fmt.Sprintf("%s: sudo failed, %v, and said nothing", a.what, a.exit)
	}
	return fmt.Sprintf("%s: sudo failed, %v: %s", a.what, a.exit, a.said)
}

// refusesPassword reports whether sudo said it refused the password.
func (a *sudoAnswer) refusesPassword() bool {
	return slices.ContainsFunc(passwordRefusals, func(words string) bool { return strings.Contains(a.said, words) })
}
