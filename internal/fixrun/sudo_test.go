package fixrun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/doctor"
)

// fakeSudo writes a fake sudo in dir, and returns its path. It records each
// call's arguments, each in brackets, as a line of dir/sudo.args, and the
// line it reads for a password as a line of dir/sudo.stdin. Called as
//
//	sudo -n true
//
// it runs check, which says whether sudo needs a password. Called with
//
//	sudo -S -k -p '' …
//
// it reads a password into $password, then runs take, which refuses it by
// failing. Either form runs the command after --, or succeeds if there is
// none.
func fakeSudo(t *testing.T, dir, check, take string) string {
	t.Helper()
	args, stdin := quote(filepath.Join(dir, "sudo.args")), quote(filepath.Join(dir, "sudo.stdin"))
	return script(t, dir, "sudo", `for a in "$@"; do printf '[%s]' "$a"; done >> `+args+`
echo >> `+args+`
case "$1" in
-n)
	if [ "$2" = true ]; then
		`+check+`
	fi
	[ "$2" = -- ] || exit 2
	shift 2
	exec "$@"
	;;
-S)
	IFS= read -r password
	printf '%s\n' "$password" >> `+stdin+`
	`+take+`
	[ "$5" = true ] && exit 0
	[ "$5" = -- ] || exit 2
	shift 5
	exec "$@"
	;;
esac
exit 2`)
}

// quote returns s as one word of a shell script.
func quote(s string) string { return doctor.CommandLine([]string{s}) }

// takes is a fakeSudo's take that takes password, and refuses any other,
// saying as sudo does in the C locale.
func takes(password string) string {
	return refuses(password, "Sorry, try again.\nsudo: 1 incorrect password attempt")
}

// refuses is a fakeSudo's take that refuses any password but password,
// saying said.
func refuses(password, said string) string {
	return `[ "$password" = ` + quote(password) + ` ] || { printf '%s\n' ` + quote(said) + ` >&2; exit 1; }`
}

// The checks of a fake sudo: none needs a password, or every one does.
const (
	noPassword    = `exit 0`
	needsPassword = `echo 'sudo: a password is required' >&2; exit 1`
)

func TestSudoWithoutPassword(t *testing.T) {
	dir := t.TempDir()
	commands := [][]string{{script(t, dir, "one", `echo one`), "a b"}, {script(t, dir, "two", `echo two`)}}
	h := newHarness(t, Account{Name: "homestead", Sudo: fakeSudo(t, dir, noPassword, takes(""))})
	h.start(t, failed(commands...), "")

	got := h.wait(t)
	if got.ExitCode != 0 || got.Err != "" || got.Output != output(commands, "one\n", "two\n") {
		t.Errorf("the run = %+v, want both commands' output, ended well", got)
	}
	want := []string{"[-n][true]", "[-n][--][" + commands[0][0] + "][a b]", "[-n][--][" + commands[1][0] + "]"}
	if got := fileLines(t, filepath.Join(dir, "sudo.args")); !slices.Equal(got, want) {
		t.Errorf("sudo ran with %q, want %q", got, want)
	}
	if got := fileLines(t, filepath.Join(dir, "sudo.stdin")); got != nil {
		t.Errorf("sudo read %q, want nothing", got)
	}
}

func TestSudoNeedsAPassword(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	check := failed([]string{script(t, dir, "fix", `touch "$1"`), ran})
	h := newHarness(t, Account{Name: "homestead", Sudo: fakeSudo(t, dir, needsPassword, takes("secret"))})
	// A second Start asks again: the first one left the runner free.
	for range 2 {
		if outcome, err := h.runner.Start(context.Background(), check, "", caller); outcome != PasswordNeeded || err != nil {
			t.Errorf("Start = %v, %v, want a password needed", outcome, err)
		}
	}
	h.noRun(t)
	missing(t, ran)
	if got, want := fileLines(t, filepath.Join(dir, "sudo.args")), []string{"[-n][true]", "[-n][true]"}; !slices.Equal(got, want) {
		t.Errorf("sudo ran with %q, want %q", got, want)
	}
}

// sudo refuses a password saying "Sorry, try again." after each wrong one,
// and, as it gives up, how many it was given.
func TestSudoRefusesThePassword(t *testing.T) {
	for _, said := range []string{"Sorry, try again.\nsudo: 1 incorrect password attempt", "Sorry, try again.", "sudo: 3 incorrect password attempts"} {
		dir := t.TempDir()
		ran := filepath.Join(dir, "ran")
		check := failed([]string{script(t, dir, "fix", `touch "$1"`), ran})
		h := newHarness(t, Account{Name: "homestead", Sudo: fakeSudo(t, dir, needsPassword, refuses("secret", said))})
		if outcome, err := h.runner.Start(context.Background(), check, "wrong", caller); outcome != PasswordRefused || err != nil {
			t.Errorf("sudo saying %q: Start = %v, %v, want the password refused", said, outcome, err)
		}
		h.noRun(t)
		missing(t, ran)
		if got, want := fileLines(t, filepath.Join(dir, "sudo.args")), []string{"[-n][true]", "[-S][-k][-p][][true]"}; !slices.Equal(got, want) {
			t.Errorf("sudo ran with %q, want %q", got, want)
		}
		if got, want := fileLines(t, filepath.Join(dir, "sudo.stdin")), []string{"wrong"}; !slices.Equal(got, want) {
			t.Errorf("sudo read %q, want %q", got, want)
		}
	}
}

// sudo -S failing for another reason than the password, such as an account
// that is not in the sudoers file, is an error with what sudo said: asking
// for the password again would not help. It leaves the runner free.
func TestSudoThatRefusesTheAccountIsAnError(t *testing.T) {
	const password = "secret"
	dir := t.TempDir()
	said := "homestead is not in the sudoers file."
	h := newHarness(t, Account{Name: "homestead", Sudo: fakeSudo(t, dir, needsPassword, `printf '%s\n' `+quote(said)+` >&2; exit 1`)})
	for range 2 {
		outcome, err := h.runner.Start(context.Background(), failed([]string{"true"}), password, caller)
		if outcome != 0 || err == nil || errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), said) || strings.Contains(err.Error(), password) {
			t.Errorf("Start = %v, %v, want an error that is no refusal, saying %q", outcome, err, said)
		}
	}
	h.noRun(t)
	want := []string{"[-n][true]", "[-S][-k][-p][][true]", "[-n][true]", "[-S][-k][-p][][true]"}
	if got := fileLines(t, filepath.Join(dir, "sudo.args")); !slices.Equal(got, want) {
		t.Errorf("sudo ran with %q, want %q", got, want)
	}
}

func TestSudoWithPassword(t *testing.T) {
	const password = "correct horse"
	dir := t.TempDir()
	stdin := filepath.Join(dir, "stdin")
	commands := [][]string{{script(t, dir, "one", `echo one; cat > "$1"`), stdin}, {script(t, dir, "two", `echo two`)}}
	h := newHarness(t, Account{Name: "homestead", Sudo: fakeSudo(t, dir, needsPassword, takes(password))})
	h.start(t, failed(commands...), password)

	got := h.wait(t)
	if got.ExitCode != 0 || got.Err != "" || got.Output != output(commands, "one\n", "two\n") {
		t.Errorf("the run = %+v, want both commands' output, ended well", got)
	}
	sudo := "[-S][-k][-p][][--]"
	want := []string{"[-n][true]", "[-S][-k][-p][][true]", sudo + "[" + commands[0][0] + "][" + stdin + "]", sudo + "[" + commands[1][0] + "]"}
	if got := fileLines(t, filepath.Join(dir, "sudo.args")); !slices.Equal(got, want) {
		t.Errorf("sudo ran with %q, want %q", got, want)
	}
	if got, want := fileLines(t, filepath.Join(dir, "sudo.stdin")), []string{password, password, password}; !slices.Equal(got, want) {
		t.Errorf("sudo read %q, want the password for the check and for each command", got)
	}
	if in, err := os.ReadFile(stdin); err != nil || len(in) != 0 {
		t.Errorf("a command's standard input held %q (%v), want nothing: sudo read the password", in, err)
	}
	if latest, _ := h.runner.Latest(); strings.Contains(fmt.Sprintf("%+v", latest), password) {
		t.Errorf("the run holds the password: %+v", latest)
	}
	for _, line := range h.log.Take() {
		if strings.Contains(line, password) {
			t.Errorf("the log holds the password: %q", line)
		}
	}
}

// sudo reads a password up to a line break, and would pass the rest to the
// command: a password with one is refused, and goes nowhere.
func TestPasswordWithALineBreak(t *testing.T) {
	for _, password := range []string{"a\nb", "a\rb"} {
		dir := t.TempDir()
		h := newHarness(t, Account{Name: "homestead", Sudo: fakeSudo(t, dir, needsPassword, takes(password))})
		outcome, err := h.runner.Start(context.Background(), failed([]string{"true"}), password, caller)
		if !errors.Is(err, ErrRefused) || strings.Contains(err.Error(), password) {
			t.Errorf("Start with %q = %v, %v, want a refusal that does not hold the password", password, outcome, err)
		}
		if got, want := fileLines(t, filepath.Join(dir, "sudo.args")), []string{"[-n][true]"}; !slices.Equal(got, want) {
			t.Errorf("sudo ran with %q, want %q", got, want)
		}
		h.noRun(t)
	}
}

func TestNotRootAndNoSudo(t *testing.T) {
	h := newHarness(t, Account{Name: "homestead"})
	outcome, err := h.runner.Start(context.Background(), failed([]string{"true"}), "", caller)
	if want := "this node's Homestead runs as homestead, which is not root, and the node has no sudo"; !errors.Is(err, ErrRefused) || err.Error() != want {
		t.Errorf("Start = %v, %v, want the refusal %q", outcome, err, want)
	}
	h.noRun(t)
}

// sudo -n true failing other than for a password is an error, with what
// sudo said, and leaves the runner free.
func TestSudoThatFailsIsAnError(t *testing.T) {
	dir := t.TempDir()
	said := `sudo: The "no new privileges" flag is set, which prevents sudo from running as root.`
	h := newHarness(t, Account{Name: "homestead", Sudo: fakeSudo(t, dir, `echo '`+said+`' >&2; exit 1`, takes(""))})
	for range 2 {
		outcome, err := h.runner.Start(context.Background(), failed([]string{"true"}), "", caller)
		if err == nil || errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), said) {
			t.Errorf("Start = %v, %v, want an error that is no refusal, saying %q", outcome, err, said)
		}
	}
	h.noRun(t)
}

// A Start that is still asking sudo holds the runner: a second Start is
// busy, and does not ask sudo too.
func TestBusyWhileAskingSudo(t *testing.T) {
	dir := t.TempDir()
	wait := fifo(t, dir)
	sudo := fakeSudo(t, dir, `read line < `+quote(wait)+`; exit 0`, takes(""))
	h := newHarness(t, Account{Name: "homestead", Sudo: sudo})
	first := make(chan error, 1)
	go func() {
		outcome, err := h.runner.Start(context.Background(), failed([]string{"true"}), "", caller)
		if err == nil && outcome != Started {
			err = fmt.Errorf("outcome %v", outcome)
		}
		first <- err
	}()

	// Opening the pipe waits until the fake sudo opens it: the first Start
	// is asking sudo.
	w, err := os.OpenFile(wait, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	// A second Start that asked sudo too would wait on the pipe as well:
	// its ctx ends that wait, so that the test fails rather than hangs.
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	if outcome, err := h.runner.Start(ctx, failed([]string{"true"}), "", caller); outcome != Busy || err != nil {
		t.Errorf("a second Start while the first asks sudo = %v, %v, want busy", outcome, err)
	}
	if _, err := w.WriteString("go\n"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-first:
		if err != nil {
			t.Fatalf("the first Start: %v, want started", err)
		}
	case <-time.After(patience):
		t.Fatalf("the first Start did not return within %v", patience)
	}
	h.wait(t)
	if got, want := fileLines(t, filepath.Join(dir, "sudo.args")), []string{"[-n][true]", "[-n][--][true]"}; !slices.Equal(got, want) {
		t.Errorf("sudo ran with %q, want %q", got, want)
	}
}
