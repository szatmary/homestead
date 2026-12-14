package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// inheritedMode, set in a run of this test binary's environment, makes the
// run a child of the tests below, which does what the value names
// (inheritedChild).
const inheritedMode = "HOMESTEAD_TEST_INHERITED"

// highFD is the high descriptor a child leaves open across exec, as a
// caller could, beside the lowest free one, before it drops what it
// inherited: past every soft limit on open files the test sets.
const highFD = 1500

// resources are the resource limits the helper sets, by name.
var resources = map[string]int{
	"file size":     unix.RLIMIT_FSIZE,
	"CPU time":      unix.RLIMIT_CPU,
	"data":          unix.RLIMIT_DATA,
	"address space": unix.RLIMIT_AS,
	"stack":         unix.RLIMIT_STACK,
	"core dumps":    unix.RLIMIT_CORE,
	"open files":    unix.RLIMIT_NOFILE,
}

// spoiled are the soft limits a child gives itself, as a caller could,
// before it drops what it inherited: each lower than the helper's, but
// that of core dumps, which is its hard limit. Each leaves the child room
// to run. A Mac refuses a Go process any limit on data or address space
// (EINVAL), so a child there leaves those as they are.
var spoiled = map[string]uint64{
	"file size":     1 << 20,
	"CPU time":      1000,
	"data":          64 << 30,
	"address space": 256 << 30,
	"stack":         1 << 20,
	"open files":    64,
}

// report is what a child that dropped what it inherited finds of its own
// process.
type report struct {
	Err         string // what dropping failed with, if it did
	Limits      map[string]syscall.Rlimit
	Groups      []int
	Leader      bool // it leads its own session
	NoTerminal  bool // it has no controlling terminal
	OOMScore    string
	CloseOnExec map[int]bool // of each descriptor it left open
}

// inheritedChild does, as a child of a test, what mode names, and returns
// its exit status.
func inheritedChild(mode string) int {
	switch mode {
	case "drop":
		r, err := spoilAndDrop()
		if err != nil {
			fmt.Println(err)
			return 1
		}
		if err := json.NewEncoder(os.Stdout).Encode(r); err != nil {
			fmt.Println(err)
			return 1
		}
		return 0
	case "leave":
		if err := leaveSession(); err != nil {
			fmt.Println(err)
			return 0
		}
		fmt.Println(terminalState())
		return 0
	case "stdin":
		if err := (system{}).NullStdin(); err != nil {
			fmt.Println(err)
			return 0
		}
		var in, null unix.Stat_t
		if err := errors.Join(unix.Fstat(0, &in), unix.Stat(os.DevNull, &null)); err != nil {
			fmt.Println(err)
			return 0
		}
		if in.Rdev == null.Rdev && in.Mode&unix.S_IFMT == unix.S_IFCHR {
			fmt.Println("/dev/null")
		} else {
			fmt.Printf("not /dev/null: mode %o, device %d\n", in.Mode, in.Rdev)
		}
		return 0
	case "signals":
		// The helper as its caller signals it: then a command it runs.
		dropCallerSignals()
		for _, sig := range callerSignals {
			if err := syscall.Kill(os.Getpid(), sig.(syscall.Signal)); err != nil {
				fmt.Println(err)
				return 1
			}
		}
		time.Sleep(100 * time.Millisecond)
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), inheritedMode+"=ignored")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Println(err)
		}
		fmt.Println("alive")
		return 0
	case "ignored":
		var ignored []string
		for _, sig := range callerSignals {
			if signal.Ignored(sig) {
				ignored = append(ignored, sig.String())
			}
		}
		fmt.Printf("ignored: %q\n", ignored)
		return 0
	case "pipe":
		// The helper as its caller closes the pipe its output goes to.
		dropCallerSignals()
		r := &runner{}
		w := r.writer(os.Stdout)
		err := r.within(func() error {
			_, err := fmt.Fprintln(w, "the fix's output")
			return err
		})
		fmt.Fprintf(os.Stderr, "went on: %v\n", err)
		return 0
	case "shell":
		// A shell, that leads a session with a terminal, and starts the
		// helper as a job: a process group's leader in its session.
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), inheritedMode+"=leave")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Run(); err != nil {
			fmt.Println(err)
		}
		return 0
	}
	fmt.Printf("no mode %q\n", mode)
	return 1
}

// terminalState says whether the process has a controlling terminal.
func terminalState() string {
	f, err := os.Open("/dev/tty")
	if errors.Is(err, unix.ENXIO) {
		return "no terminal"
	}
	if err != nil {
		return err.Error()
	}
	f.Close()
	return "a terminal"
}

// spoilAndDrop gives the process the state a hostile caller could, then
// drops what it inherited, as the helper does (all of dropSteps, but the
// groups unless it runs as root), and reports what it finds.
func spoilAndDrop() (report, error) {
	low, err := unix.Open(os.DevNull, unix.O_RDONLY, 0) // not close-on-exec
	if err != nil {
		return report{}, err
	}
	if err := unix.Dup2(low, highFD); err != nil {
		return report{}, fmt.Errorf("leave descriptor %d open: %w", highFD, err)
	}
	for name, resource := range resources {
		if runtime.GOOS == "darwin" && (name == "data" || name == "address space") {
			continue
		}
		var l syscall.Rlimit
		if err := syscall.Getrlimit(resource, &l); err != nil {
			return report{}, err
		}
		if soft, ok := spoiled[name]; ok {
			l.Cur = soft
		} else {
			l.Cur = l.Max
		}
		if err := syscall.Setrlimit(resource, &l); err != nil {
			return report{}, fmt.Errorf("spoil the %s limit: %w", name, err)
		}
	}
	root := os.Geteuid() == 0
	if root {
		if err := syscall.Setgroups([]int{4, 27}); err != nil {
			return report{}, err
		}
	}
	if runtime.GOOS == "linux" {
		if err := os.WriteFile("/proc/self/oom_score_adj", []byte("500"), 0); err != nil {
			return report{}, err
		}
	}

	var r report
	for _, s := range dropSteps {
		if s.what == groupsStep && !root {
			continue
		}
		if err := s.do(); err != nil {
			r.Err = s.what + ": " + err.Error()
			break
		}
	}

	r.Limits = map[string]syscall.Rlimit{}
	for name, resource := range resources {
		var l syscall.Rlimit
		if err := syscall.Getrlimit(resource, &l); err != nil {
			return report{}, err
		}
		r.Limits[name] = l
	}
	if r.Groups, err = syscall.Getgroups(); err != nil {
		return report{}, err
	}
	sid, err := unix.Getsid(0)
	if err != nil {
		return report{}, err
	}
	r.Leader = sid == os.Getpid()
	r.NoTerminal = terminalState() == "no terminal"
	if runtime.GOOS == "linux" {
		score, err := os.ReadFile("/proc/self/oom_score_adj")
		if err != nil {
			return report{}, err
		}
		r.OOMScore = strings.TrimSpace(string(score))
	}
	r.CloseOnExec = map[int]bool{}
	for _, fd := range []int{low, highFD} {
		flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
		if err != nil {
			return report{}, fmt.Errorf("descriptor %d: %w", fd, err)
		}
		r.CloseOnExec[fd] = flags&unix.FD_CLOEXEC != 0
	}
	return r, nil
}

// runChild runs this test binary as a child in mode, with the command
// line prefix before it, and returns what it printed.
func runChild(t *testing.T, mode string, prefix ...string) string {
	t.Helper()
	args := append(prefix, "env", inheritedMode+"="+mode, os.Args[0])
	cmd := exec.Command(args[0], args[1:]...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("the child: %v: %s", err, out.String())
	}
	return out.String()
}

// checkDropped fails t unless the child's report r shows what it inherited
// dropped: no limit on a file's size, CPU time, data or address space; no
// core dumps; an 8 MiB stack and 1024 open files, soft; no controlling
// terminal; on Linux, an OOM score adjustment of 0; and each descriptor
// left open marked close-on-exec.
func checkDropped(t *testing.T, r report) {
	t.Helper()
	if r.Err != "" {
		t.Fatalf("dropping what it inherited failed: %s", r.Err)
	}
	unlimited := syscall.Rlimit{Cur: unix.RLIM_INFINITY, Max: unix.RLIM_INFINITY}
	for name, want := range map[string]syscall.Rlimit{"file size": unlimited, "CPU time": unlimited, "data": unlimited, "address space": unlimited, "core dumps": {}} {
		if got := r.Limits[name]; got != want {
			t.Errorf("the %s limit is %+v, want %+v", name, got, want)
		}
	}
	if got := r.Limits["stack"]; got.Cur != 8<<20 || got.Max < got.Cur || runtime.GOOS == "linux" && got.Max != unix.RLIM_INFINITY {
		t.Errorf("the stack limit is %+v, want 8 MiB soft, and no less hard: on Linux, none", got)
	}
	if got := r.Limits["open files"]; got.Cur != 1024 || got.Max < got.Cur {
		t.Errorf("the open files limit is %+v, want 1024 soft, and no less hard", got)
	}
	if !r.NoTerminal {
		t.Error("the child still has a controlling terminal")
	}
	if runtime.GOOS == "linux" && r.OOMScore != "0" {
		t.Errorf("the OOM score adjustment is %s, want 0", r.OOMScore)
	}
	if len(r.CloseOnExec) != 2 {
		t.Errorf("the child reports on the descriptors %v, want the two it left open", r.CloseOnExec)
	}
	for fd, closes := range r.CloseOnExec {
		if !closes {
			t.Errorf("descriptor %d is not close-on-exec", fd)
		}
	}
}

// decode returns the report a child printed as out.
func decode(t *testing.T, out string) report {
	t.Helper()
	var r report
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("the child printed %q: %v", out, err)
	}
	return r
}

// A caller's limits, terminal, OOM score and open descriptors don't reach
// what the helper runs: dropping them sets each to the helper's own. A
// child that leads no process group starts a session of its own.
func TestDropInherited(t *testing.T) {
	r := decode(t, runChild(t, "drop"))
	checkDropped(t, r)
	if !r.Leader {
		t.Error("the child leads no session of its own")
	}
	if os.Geteuid() == 0 && slices.ContainsFunc(r.Groups, func(g int) bool { return g != 0 }) {
		t.Errorf("the child is in the groups %v, want none but root's", r.Groups)
	}
}

// A process group's leader in a session with a terminal, as a job a shell
// starts, can't start a session: it gives up the terminal instead.
func TestLeaveSessionAsAJob(t *testing.T) {
	if got := shellOnATerminal(t, "shell"); got != "no terminal\n" {
		t.Errorf("the job printed %q, want %q", got, "no terminal\n")
	}
}

// The leader of a session with a terminal is refused: it can't give the
// terminal up without hanging up the terminal's other jobs.
func TestLeaveSessionRefusesASessionLeader(t *testing.T) {
	if got, want := shellOnATerminal(t, "leave"), errSessionLeader.Error()+"\n"; got != want {
		t.Errorf("the session's leader printed %q, want %q", got, want)
	}
}

// shellOnATerminal runs this test binary as a child in mode, as the
// leader of a new session whose controlling terminal is a new
// pseudo-terminal, and returns what it printed.
func shellOnATerminal(t *testing.T, mode string) string {
	t.Helper()
	master, terminal := openPTY(t)
	defer master.Close()
	defer terminal.Close()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), inheritedMode+"="+mode)
	var out bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = terminal, &out, &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Run(); err != nil {
		t.Fatalf("the child: %v: %s", err, out.String())
	}
	return out.String()
}

// The helper's stdin is /dev/null, whatever its caller gave it.
func TestNullStdin(t *testing.T) {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), inheritedMode+"=stdin")
	cmd.Stdin = strings.NewReader("input from the caller\n")
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "/dev/null\n" {
		t.Errorf("the child: %v, printed %q; want %q", err, out, "/dev/null\n")
	}
}
