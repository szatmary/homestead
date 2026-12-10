# Containers on the Page, and the Doctor: Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use
> superpowers:subagent-driven-development (recommended) or
> superpowers:executing-plans to implement this plan task-by-task. Steps
> use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Containers defined as quadlet files run on every node with
Podman. They are created and watched from the web page, the API and the
CLI. A Doctor tab reports software a node is missing.

**Architecture:**
- A container is a `workload` store record holding its quadlet file.
- Every node runs a reconciler. Through an engine interface (Podman plus
  systemd over D-Bus), it writes `homestead-<name>.container` into
  systemd's quadlet directory and starts it.
- Each node reports its Doctor checks and its containers' states in its
  heartbeat.
- A new `WorkloadsService` creates, edits, converts and watches
  containers.
- The Svelte page adds the Workloads tab (list, container page, and a
  form-and-file editor) and the Doctor tab.

**Tech Stack:** Go 1.x with bbolt, Connect RPC (buf), and
`github.com/coreos/go-systemd/v22/dbus`. Svelte 5 with Vitest.

**Spec:** `docs/superpowers/specs/2026-12-06-first-workload-and-doctor-design.md`
(parent: `docs/superpowers/specs/2026-12-02-homestead-architecture-design.md`).
Read the spec's sections 4, 6 and 8 before any task: section numbers
below (§6.4 and so on) are the spec's.

## Global Constraints

**Dependencies and platform**
- Builds are `CGO_ENABLED=0`.
- The daemon never links Podman's Go packages.
- The one new Go dependency is `github.com/coreos/go-systemd/v22`, which is
  pure Go.
- The daemon runs only three outside commands:
  - `podman --version`, for the Doctor;
  - Podman's generator with `--dryrun`, for the reason it made no unit
    (§6.12, Task 15);
  - a Doctor fix's own commands, with sudo when the daemon is not root
    (§6.13, Task 16).

  systemd is driven over D-Bus, never with `systemctl`.

**Files on the node**
- Homestead reads, writes and deletes only
  `/etc/containers/systemd/homestead-<name>.container`, and only files
  whose first line is its header.
- That header is `# Written by Homestead; changes made here are
  overwritten.`
- The unit is `homestead-<name>.service`.
- A written file has mode `0600`. Writing it creates the directory with
  mode `0755` if it is missing.
- The written file gets `TimeoutStartSec=900` in `[Service]` unless the
  file sets `TimeoutStartSec=` itself.

**Definitions**
- A container's name is a DNS label: lowercase letters, digits and `-`,
  1 to 63 characters, starting and ending with a letter or digit. It
  comes from the file name `<name>.container`.
- A file is at most 64 KiB (`quadlet.MaxFileBytes = 64 << 10`).
- The API's request limit, `maxRequestBytes`, is `256 << 10`.
- `[Homestead]` holds exactly `Placement=every-node`, the only placement.
  Any other key is refused, and the error names it.
- `[Container]` with `Image=` is required.

**Timings and versions**
- A reconciler pass runs on every change and every 10 s.
- A container that is inactive or failed is started at most once a minute.
- The Doctor runs at start and every 60 s.
- Podman must be 4.4 or later.

**Rules carried over from the project**
- No fallbacks: errors are specific, and nothing is skipped silently.
- An error that persists is logged once until it changes, with the
  daemon's existing `failureLog` pattern.
- Follow the comment style of the surrounding code.
- The repo is public. Committed files contain no IP addresses, real host
  names, user names or network names.
- Every commit ends with the trailer
  `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.
- After any `.proto` change, run `make gen` and commit both `gen/` and
  `web/src/gen/`.

**Tests**
- Go: `go test ./...` on the Mac.
- Linux-only code also runs with `make remote-test HOST=<a test board>`. The boards
  run the test binary as their user, not root, and tests must not need
  root.
- Web: `cd web && npm test && npm run check`.

## Review Focus

The input classes and failure modes most likely to bite a user, which the
spec implies but does not test directly. Each has a test in the task named.

1. **A file pasted from Windows.** CRLF line endings, or a UTF-8 BOM. It
   parses, round-trips byte-for-byte, and the written quadlet keeps its
   endings. Tasks 1 and 2.
2. **Environment values with spaces, quotes, `\`, `$` or `%`.** A value
   typed in the form survives the file and back exactly. `%` is left as
   written, since systemd expands specifiers. Task 2.
3. **A node where `/etc/containers/systemd` does not exist yet,** such as a
   fresh Podman install. The first write creates it, and nothing fails.
   Task 5.
4. **A file named `homestead-x.container` that Homestead did not write.**
   It is never removed or overwritten, and the container `x` is reported
   failed with the reason. Tasks 4 and 5.
5. **Switching to the Form tab while the file has a problem.** The form
   says to fix the file first, the file's text is not lost, and switching
   back shows it unchanged. Task 13.

---

### Task 1: Parse quadlet files and check a definition

**Files:**
- Create: `internal/quadlet/unit.go` (the unit-file parser, unexported),
  `internal/quadlet/definition.go`, `internal/quadlet/unit_test.go`,
  `internal/quadlet/definition_test.go`,
  `internal/quadlet/testdata/` (test files), `examples/hello.container`
  (exact text: spec §6.10)

**Interfaces:**
- Produces:

```go
package quadlet

const MaxFileBytes = 64 << 10

type Placement int

const PlacementEveryNode Placement = 1

// Problem is one thing wrong with a file. Line counts from 1; 0 is the
// file as a whole.
type Problem struct {
	Line    int
	Message string
}

// Problems is an error: "line 7: …; line 9: …".
type Problems []Problem

func (p Problems) Error() string

// NameFromFileName("hello.container") is "hello". Any other suffix, or a
// name CheckName refuses, is an error saying why.
func NameFromFileName(fileName string) (string, error)

// CheckName applies the DNS-label rule.
func CheckName(name string) error

// Check checks file as the definition of the container name (spec §6.1)
// and returns its placement. Its error is Problems, or CheckName's.
func Check(name string, file []byte) (Placement, error)

// Quadlet returns file without its [Homestead] section: every other byte
// unchanged. file must pass Check.
func Quadlet(file []byte) []byte
```

The parser follows systemd's unit syntax:
- `[Section]` headers;
- `Key=Value` lines, where a key may repeat;
- comments starting with `#` or `;`;
- a trailing `\` continues the value on the next line, and a line inside
  a continuation is never a header;
- `\n` and `\r\n` endings, and a UTF-8 BOM before the first line, all kept
  for round trips;
- non-UTF-8 input is a Problem at line 0.

Each parsed line keeps its raw bytes and line number.

- [ ] **Step 1: Write the failing tests**

```go
func TestNameFromFileName(t *testing.T) // table:
// "hello.container" -> "hello"; "x.container" -> "x"; 63 'a' + ".container" -> ok
// "Hello.container", "-x.container", "x-.container", "a_b.container", "new.container" (reserved: the page's #/workloads/new),
// 64 'a' + ".container", "hello.pod", "hello" -> error
func TestCheckHelloExample(t *testing.T)      // examples/hello.container -> PlacementEveryNode, nil
func TestCheckRefusals(t *testing.T)          // table, each error is Problems with these:
// no [Homestead]                       -> line 0, message contains "Placement=every-node"
// "Placement=one-node"                 -> that line, contains "every-node"
// "[Homestead]\nPlacement=every-node\nFoo=1" -> line 3, contains "Foo"
// no [Container] / no Image=           -> message contains "Image="
// 64<<10 + 1 bytes                     -> line 0, contains "64 KiB"
// invalid UTF-8                        -> line 0
func TestContinuationLineIsNotAHeader(t *testing.T) // "Exec=a \\\n[b]" parses with no new section
func TestCRLFAndBOMAccepted(t *testing.T)
func TestQuadletStripsOnlyHomestead(t *testing.T)
// [Homestead] in the middle: result == input with exactly that section's
// lines (header through the line before the next header) removed; a CRLF
// input keeps CRLF
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/quadlet/`
Expected: FAIL (the package has no code).

- [ ] **Step 3: Implement `unit.go` and `definition.go`, and write
  `examples/hello.container`**

- [ ] **Step 4: Run them to see them pass**

Run: `go test ./internal/quadlet/`
Expected: PASS.

- [ ] **Step 5: Commit**

Commit message: `quadlet: parse unit files and check container
definitions`.

### Task 2: Convert between the form's fields and the file

**Files:**
- Create: `internal/quadlet/fields.go`, `internal/quadlet/fields_test.go`,
  and more files in `internal/quadlet/testdata/`

**Interfaces:**
- Consumes: Task 1's parser, `Placement`, `Problems`.
- Produces:

```go
type Port struct {
	Host, Container uint16
	Protocol        string // "tcp" or "udp"
}
type EnvVar struct{ Key, Value string }
type Fields struct {
	Image       string
	Command     string
	Ports       []Port
	Environment []EnvVar
	Placement   Placement
}

// Setting is one line only in the file.
type Setting struct {
	Line                int
	Section, Key, Value string
}

// FieldsFromFile's error is Problems; on error the fields are zero.
func FieldsFromFile(file []byte) (Fields, []Setting, error)

// FileFromFields: current nil writes a new file.
func FileFromFields(f Fields, current []byte) ([]byte, error)
```

**What the fields hold:**
- `Command` is `Exec=`'s value as written, quoting and all.
- `Environment` holds every assignment of every `Environment=` line, in
  order:
  - systemd quoting is removed (a double- or single-quoted word, with `\`
    escapes);
  - `%` is left as written.
- `PublishPort=H:C` and `H:C/udp|tcp`, with both ports from 1 to 65535,
  become `Ports`. Any other `PublishPort=` (one with an IP, a range, or a
  container port alone) is a `Setting`.
- Every line that is not a modelled key is a `Setting`, comments and blank
  lines excepted.

**How `FileFromFields` edits a file:**
- Only modelled keys' lines change. `Image=` and `Exec=` are rewritten in
  place.
- A new `Exec=` goes after `Image=`. An emptied `Command` removes it.
- A removed port's line is deleted. A changed port is rewritten in place.
- A new port or variable goes after the last line of its key in
  `[Container]`, or after `Image=` if there is none.
- An `Environment=` line holding a changed or removed variable is
  rewritten from its remaining variables, and deleted if it is left empty.
- A value with whitespace, `"` or `\` is written double-quoted, with `\"`
  and `\\` escaped.
- `tcp` is written with no suffix.
- A new file contains, in order:
  - `[Homestead]` with `Placement=every-node`;
  - a blank line;
  - `[Container]`, then `Image=`, then `Exec=` if a command is set, then
    one line per port, then one line per variable.

**What `FileFromFields` refuses (Problems):**
- an empty image;
- a newline in any field;
- an environment key outside `[A-Za-z_][A-Za-z0-9_]*`;
- a port of 0;
- a protocol other than `tcp` or `udp`.

- [ ] **Step 1: Write the failing tests**

```go
func TestRoundTrip(t *testing.T)
// for every file in testdata/ (hello, whoami, CRLF, BOM, comments,
// continuations, multi-variable Environment, IP-bound PublishPort):
// f, _, err := FieldsFromFile(b); got, err := FileFromFields(f, b); got == b
func TestFieldsFromWhoami(t *testing.T)
// Image "docker.io/traefik/whoami:latest";
// Ports [{8089 80 tcp}]; Environment [{TZ America/Los_Angeles}];
// Settings include {Section "Container", Key "Memory", Value "128m"} with its line
func TestEditTouchesOnlyItsLine(t *testing.T)    // port 8089->8090 in a commented file: exactly one line differs
func TestNewFile(t *testing.T)                   // whoami fields, nil current -> exact expected text
func TestEnvironmentValuesSurvive(t *testing.T)  // values `a b"c`, `x\y`, `$HOME`, `50%` round-trip through FileFromFields then FieldsFromFile
func TestRemoveVariableFromSharedLine(t *testing.T) // "Environment=A=1 B=2", drop B -> "Environment=A=1"
func TestProblemsHaveLines(t *testing.T)         // bad file -> Problems with line numbers, zero Fields
func TestFieldRefusals(t *testing.T)             // each refusal above
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/quadlet/`
Expected: FAIL.

- [ ] **Step 3: Implement `fields.go`**

- [ ] **Step 4: Run them to see them pass**

Run: `go test ./internal/quadlet/`
Expected: PASS.

- [ ] **Step 5: Commit**

Commit message: `quadlet: convert between form fields and the file`.

### Task 3: The workload record

**Files:**
- Modify:
  - `proto/homestead/v1/records.proto`
  - `proto/homestead/v1/peer.proto`: the `Record.kind` comment lists
    `workload`
  - `internal/store/store.go`: add `KindWorkload` to `kinds`
  - `internal/records/records.go`: a `Check` case
- Create: `internal/records/workloads.go`,
  `internal/records/workloads_test.go`

**Interfaces:**
- Consumes: `quadlet.CheckName` and `quadlet.Check`.
- Produces:

```proto
enum WorkloadPlacement {
  WORKLOAD_PLACEMENT_UNSPECIFIED = 0;
  WORKLOAD_PLACEMENT_EVERY_NODE = 1;
}
message WorkloadRecord {
  string kind = 1;                 // "container"
  bytes file = 2;                  // the whole definition, [Homestead] included
  WorkloadPlacement placement = 3;
}
```

```go
const store.KindWorkload store.Kind = "workload"

const records.WorkloadKindContainer = "container"

type records.Workload struct {
	Name  string
	Rec   *pb.WorkloadRecord
	Stamp hlc.Stamp
}

func records.Workloads(s *store.Store) ([]records.Workload, error) // live ones, sorted by name
func records.WorkloadNamed(s *store.Store, name string) (records.Workload, bool, error)
func records.CheckedWorkload(r store.Record) (records.Workload, error)
```

`Check` refuses a record in any of these cases:
- the id fails `quadlet.CheckName`;
- `kind` is not `"container"`;
- `quadlet.Check(id, file)` fails, or its placement disagrees with
  `placement`;
- the encoded size exceeds `quadlet.MaxFileBytes + 1024`
  (`checkEncodedSize`).

A deletion passes.

- [ ] **Step 1: Write the failing tests**

```go
func TestCheckWorkload(t *testing.T)
// valid hello record passes; kind "quadlet" refused; id "Hello" refused;
// placement UNSPECIFIED with an every-node file refused; a file without
// Image= refused with the Problem's text in the error; deletion passes
func TestWorkloadsSortedAndLive(t *testing.T) // two records + one deleted -> two, by name, with stamps
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/records/`
Expected: FAIL.

- [ ] **Step 3: Implement it, then run `make gen`**

- [ ] **Step 4: Run the tests to see them pass**

Run: `go test ./internal/records/ ./internal/store/`
Expected: PASS.

- [ ] **Step 5: Commit**

Commit message: `records: add the workload record`.

### Task 4: The Doctor's types, the engine interface, and the reconciler

**Files:**
- Create:
  - `internal/doctor/doctor.go` and `internal/doctor/doctor_test.go`
  - `internal/workload/workload.go` (types and `Engine`)
  - `internal/workload/reconciler.go` and
    `internal/workload/reconciler_test.go` (with a fake engine)

**Interfaces:**
- Produces:

```go
package doctor

type Check struct {
	Name  string // "Podman", "systemd", "Linux"
	OK    bool
	Found string // "5.4.2", "not installed"
	Fix   string // empty when OK
	Note  bool   // information the user cannot act on; never a problem
}

func Problems(checks []Check) int                // !OK && !Note
func Blocking(checks []Check) (Check, bool)      // the first !OK check, notes included

package workload

type State int

const (
	StateRunning State = iota + 1
	StateStarting
	StateStopped
	StateFailed
	StateBlocked
)

type Status struct {
	Name         string
	State        State
	Detail       string
	RunningSince time.Time // set when running
	Restarts     int
	NextStart    time.Time // set when failed
}

// Spec: Quadlet is the stored file through quadlet.Quadlet.
type Spec struct {
	Name    string
	Quadlet []byte
}

type UnitState struct {
	Found           bool
	Active          string // systemd ActiveState
	Result          string
	ActiveSince     time.Time
	SystemdRestarts int
}

var ErrForeignFile = errors.New("workload: a file Homestead did not write has this container's name")

type Engine interface {
	Checks(ctx context.Context) []doctor.Check
	Installed(ctx context.Context) ([]string, error) // names of files Homestead wrote
	Write(ctx context.Context, s Spec) (changed bool, err error)
	Remove(ctx context.Context, name string) error   // stop, then delete
	Reload(ctx context.Context) error
	Start(ctx context.Context, name string, restart bool) error
	State(ctx context.Context, name string) (UnitState, error)
}

func RemoveAll(ctx context.Context, e Engine) error // every Installed name, then Reload

const PassInterval = 10 * time.Second
const StartLimit = time.Minute

func NewReconciler(e Engine, c clock.Clock, log *slog.Logger) *Reconciler
func (r *Reconciler) SetList(specs []Spec)                 // the first call ends "no list yet"
func (r *Reconciler) SetChecks(checks []doctor.Check)
func (r *Reconciler) Run(ctx context.Context) error        // a pass at once, after each Set*, and every PassInterval
func (r *Reconciler) Statuses() []Status                   // a copy, sorted by name
```

The pass is spec §6.4, steps 1 to 5.

**Details:**
- *blocked* is `"<Check.Name>: <Check.Found>"`, and for a note its `Fix`.
- *failed* is systemd's `Result`. When the unit is not found it is: "Podman's
  quadlet generator made no unit from the file; the node's journal says
  why". A `Write` error, `ErrForeignFile` included, gives its error text.
- A failed container's `NextStart` is its last start plus `StartLimit`.

**Restarts:**
- Count each start the reconciler gives a unit that was seen running
  before, and add the unit's `SystemdRestarts`.
- A container's first start after its file is written or changed does not
  count.

**Logging:** an error from the engine is logged at Error once until its
text changes, using the daemon's `failureLog` pattern. Copy the small type
into the package, or move it somewhere shared if that is cleaner, without
importing `internal/daemon`.

- [ ] **Step 1: Write the failing tests**

```go
// doctor
func TestProblemsIgnoresNotes(t *testing.T)
func TestBlockingIncludesNotes(t *testing.T)

// reconciler, with clock.NewFake and a recording fake Engine
func TestNoListYetStartsInstalledWritesNothing(t *testing.T) // Installed ["a"] -> Start("a"), no Write/Remove/Reload
func TestBlockedTouchesNothing(t *testing.T)                 // Podman !OK -> all Blocked, Detail "Podman: not installed", no engine writes
func TestWritesReloadsOnceAndRestartsChanged(t *testing.T)   // two changed specs -> 2 Write, 1 Reload, 2 Start(restart=true)
func TestRemovesInstalledNotInList(t *testing.T)
func TestForeignFileFails(t *testing.T)                      // Write returns ErrForeignFile -> Failed with its text, no Remove
func TestStartLimit(t *testing.T)                            // failed: Start at t0; none at +10s..+50s; again at +60s
func TestStateMapping(t *testing.T)                          // active/activating/inactive/failed/!Found -> spec table
func TestRestarts(t *testing.T)
func TestEngineErrorLoggedOnce(t *testing.T)
func TestRemoveAll(t *testing.T)
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/doctor/ ./internal/workload/`
Expected: FAIL.

- [ ] **Step 3: Implement it**

- [ ] **Step 4: Run them to see them pass**

Run: `go test -race ./internal/doctor/ ./internal/workload/`
Expected: PASS.

- [ ] **Step 5: Commit**

Commit message: `workload: add the Doctor's types, the engine interface
and the reconciler`.

### Task 5: The Podman engine

**Files:**
- Create:
  - `internal/workload/podman/files.go`, which compiles on every OS:
    file logic and the Doctor's parsing;
  - `internal/workload/podman/engine_linux.go`: the systemd calls, behind
    a small unexported `systemd` interface over the go-systemd
    `*dbus.Conn` methods used;
  - `internal/workload/podman/engine_other.go`: `//go:build !linux`;
  - tests: `files_test.go` and `engine_linux_test.go`.
- Modify: `go.mod` and `go.sum`
  (`go get github.com/coreos/go-systemd/v22`).

**Interfaces:**
- Consumes: `workload.Engine`, `workload.Spec`, `workload.UnitState`,
  `workload.ErrForeignFile`, `doctor.Check`.
- Produces:

```go
package podman

const Dir = "/etc/containers/systemd"
const Header = "# Written by Homestead; changes made here are overwritten."

// New returns the engine for this OS. On Linux it is Podman with systemd,
// connecting to the system bus on each call that needs it. Elsewhere,
// Checks returns one Note: Name "Linux", Found the OS, Fix "containers
// run on Linux nodes only, for now". Every other method returns an error
// saying the same.
func New(log *slog.Logger) workload.Engine

// files.go
func render(quadlet []byte) []byte // Header line, then quadlet, plus TimeoutStartSec=900 in [Service] if unset (section added at the end if missing)
func installed(dir string) ([]string, error)
func writeFile(dir, name string, content []byte) (changed bool, err error)
func removeFile(dir, name string) error // only a file with Header
func parsePodmanVersion(out string) (major, minor, patch int, err error)
func podmanCheck(out string, runErr error, osRelease []byte) doctor.Check
func installFix(osRelease []byte) string
```

**`installFix`** reads `ID` and `ID_LIKE`:
- `debian`, `ubuntu` or `raspbian` gives `sudo apt install podman`;
- `fedora` gives `sudo dnf install podman`;
- anything else gives `install Podman 4.4 or later`.

**`podmanCheck`:**
- A missing executable gives Found `not installed` and the
  `installFix` text.
- A version below 4.4 gives Found the version and the Fix `quadlets need
  Podman 4.4 or later; this node has X`.

**`writeFile`:**
- It writes `homestead-<name>.container` atomically: a temporary file in
  `dir`, then a rename, with mode `0600`.
- It creates `dir` with mode `0755` if it is missing.
- It returns `changed=false` when the content is the same.
- It refuses, with `workload.ErrForeignFile`, an existing file whose first
  line is not `Header`.

**On Linux:**
- `Checks` runs `podman --version` (exec, with a 10 s timeout), reads
  `/etc/os-release`, and asks systemd's manager for its `Version`
  property. The systemd check fails with the Fix in spec §6.5.
- `State` reads `LoadState` (`not-found` means `Found=false`),
  `ActiveState`, `Result`, `ActiveEnterTimestamp` (microseconds) and
  `NRestarts`.
- `Start` uses `StartUnitContext`, or `RestartUnitContext` when restarting,
  with mode `"replace"`. It returns once systemd has queued the job, and
  does not wait for the job's result. The job may take up to
  `TimeoutStartSec=900` while an image downloads, and the pass must not
  stall for that long. The next pass reads `activating` as *starting* and
  a failed job as *failed*, per the spec §6.4 table. This was corrected on
  2026-12-09; the plan first said to wait.
- `Remove` stops the unit, waits, then calls `removeFile`.

- [ ] **Step 1: Write the failing tests**

```go
func TestRenderAddsHeaderAndTimeout(t *testing.T)   // no [Service] -> section appended with TimeoutStartSec=900
func TestRenderKeepsFilesTimeout(t *testing.T)      // [Service] TimeoutStartSec=30 -> unchanged apart from the header
func TestInstalledIgnoresForeign(t *testing.T)      // homestead-a (Header), homestead-b (no Header), other.container -> ["a"]
func TestWriteFile(t *testing.T)                    // creates missing dir 0755; file 0600; changed true then false; foreign -> ErrForeignFile
func TestRemoveFileRefusesForeign(t *testing.T)
func TestParsePodmanVersion(t *testing.T)           // "podman version 4.9.3", "podman version 5.7.0\n" ok; "podman 5" error
func TestPodmanCheck(t *testing.T)                  // missing, 4.3.1 too old, 4.4.0 ok, 5.4.2 ok
func TestInstallFix(t *testing.T)                   // Raspberry Pi OS (ID=debian), Ubuntu, Fedora, ID=arch
// engine_linux_test.go, with a fake systemd:
func TestStateReadsProperties(t *testing.T)
func TestStartAndRestartUseReplace(t *testing.T)
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/workload/podman/`
Expected: FAIL.

- [ ] **Step 3: Implement it**

- [ ] **Step 4: Run them to see them pass**

Run: `go test ./internal/workload/podman/`, then
`GOOS=linux go vet ./internal/workload/podman/`, then
`make remote-test HOST=<a test board>`.
Expected: PASS on all three.

- [ ] **Step 5: Commit**

Commit message: `workload: add the Podman engine`.

### Task 6: The heartbeat carries checks and container states

**Files:**
- Modify:
  - `proto/homestead/v1/records.proto`: add `WorkloadState`;
  - `proto/homestead/v1/peer.proto`: import `homestead/v1/records.proto`
    and add the messages;
  - `internal/membership/heartbeat.go`: `Report`, encode and decode;
  - `internal/membership/table.go`: `Peer` copies the new slices, as it
    does `Usage.Disks`;
  - tests in `internal/membership/`.

**Interfaces:**
- Consumes: `doctor.Check`, `workload.Status`, `workload.State`.
- Produces:

```proto
// records.proto: shared by the peer and public APIs.
enum WorkloadState {
  WORKLOAD_STATE_UNSPECIFIED = 0;
  WORKLOAD_STATE_RUNNING = 1;
  WORKLOAD_STATE_STARTING = 2;
  WORKLOAD_STATE_STOPPED = 3;
  WORKLOAD_STATE_FAILED = 4;
  WORKLOAD_STATE_BLOCKED = 5;
  WORKLOAD_STATE_NO_REPORT = 6; // public views only
  WORKLOAD_STATE_OFFLINE = 7;   // public views only
}

// peer.proto
message HeartbeatCheck {
  string name = 1;
  bool ok = 2;
  string found = 3;
  string fix = 4;
  bool note = 5;
}
message HeartbeatWorkload {
  string name = 1;
  WorkloadState state = 2;
  string detail = 3;
  google.protobuf.Timestamp running_since = 4; // unset unless running
  uint32 restarts = 5;
  google.protobuf.Timestamp next_start = 6;    // unset unless failed
}
// in Heartbeat:
repeated HeartbeatCheck checks = 11;
repeated HeartbeatWorkload workloads = 12;
```

```go
// membership.Report gains:
Checks    []doctor.Check
Workloads []workload.Status
```

Decoding refuses:
- a workload whose state is UNSPECIFIED, NO_REPORT or OFFLINE, or whose
  name is empty;
- a check whose name is empty.

Neither field is a table change (`OnChange`), and its doc comment says so.

- [ ] **Step 1: Write the failing tests**

```go
func TestHeartbeatCarriesChecksAndWorkloads(t *testing.T) // encode -> decode equal, times included
func TestDecodeRefusesBadWorkload(t *testing.T)           // NO_REPORT state; empty name
func TestPeerCopiesNewSlices(t *testing.T)                // mutate the returned Peer; the table's copy is unchanged
func TestChecksChangeIsNoTableChange(t *testing.T)
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/membership/`
Expected: FAIL.

- [ ] **Step 3: Implement it, then run `make gen`**

- [ ] **Step 4: Run them to see them pass**

Run: `go test ./internal/membership/`
Expected: PASS.

- [ ] **Step 5: Commit**

Commit message: `membership: carry Doctor checks and container states in
heartbeats`.

### Task 7: Workers receive workload records, and promotion keeps them

**Files:**
- Modify:
  - `proto/homestead/v1/peer.proto`: `MembersResponse` gains
    `repeated Record workloads = 2; // live workload records`;
  - `internal/join/members.go`:
    - `memberList` adds the live workload records;
    - the wake on node-record changes also wakes on `store.KindWorkload`
      (rename `nodeRecordChanged` to `listChanged`);
    - `MemberList` gains `Workloads []store.Record`;
    - `checkList` checks each with `records.Check`, and refuses any that is
      not of kind workload;
  - `internal/daemon/role.go` `promote`: seed the new store with
    `list.Workloads` as well as `list.Records`;
  - tests in `internal/join/` and `internal/daemon/`.

**Interfaces:**
- Produces: `join.MemberList.Workloads []store.Record`, with their stamps
  and in the order received.

- [ ] **Step 1: Write the failing tests**

```go
func TestMembersSendsWorkloads(t *testing.T)            // join
func TestMembersResendsOnWorkloadChange(t *testing.T)   // join
func TestCheckListRefusesBadWorkload(t *testing.T)      // join
func TestPromoteSeedsWorkloads(t *testing.T)            // daemon: the promoted store holds them with their stamps
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/join/ ./internal/daemon/ -run 'Members|CheckList|Promote'`
Expected: FAIL.

- [ ] **Step 3: Implement it, then run `make gen`**

- [ ] **Step 4: Run them to see them pass**

Run: `go test ./internal/join/ ./internal/daemon/`
Expected: PASS.

- [ ] **Step 5: Commit**

Commit message: `join: send workload records to workers, and keep them on
promotion`.

### Task 8: The daemon runs the Doctor and the reconciler

**Files:**
- Create: `internal/daemon/workloads.go` and
  `internal/daemon/workloads_test.go`.
- Modify:
  - `internal/daemon/core.go`: `Config.Engine` is required (add it to the
    `cfg` checks, `{"Engine", cfg.Engine == nil}`); `NewCore` makes one
    `*workload.Reconciler`, which lives across role changes;
  - `internal/daemon/run.go`: in `runRole`, start the tasks "the doctor"
    and "workloads"; `heartbeatStatus` sets `Checks` and `Workloads`;
  - `internal/daemon/write.go`: `applied` feeds the list on a
    `KindWorkload` record; add `WriteIf`;
  - `internal/daemon/worker.go`: `takeMembers` feeds the list from
    `list.Workloads`;
  - `internal/daemon/role.go`: `removed` calls `workload.RemoveAll` before
    `nodefiles.WipeCluster`, with a 30 s bound; its failure is logged at
    Error and leaving goes on. A node refused as removed at start cleans
    up the same way before it deletes its files.
  - `cmd/homestead/main.go`: `Engine: podman.New(log)`;
  - every test helper that builds a `daemon.Config` gets a fake engine.

**Interfaces:**
- Consumes: Tasks 3, 4, 5 and 7.
- Produces:

```go
const DoctorInterval = 60 * time.Second

// WriteIf writes value at k, as Write does, only if cond returns nil for
// the live record at k (ok false: none). cond runs under writeMu.
func (c *Core) WriteIf(k store.Key, value []byte, cond func(current store.Record, ok bool) error) error

// SelfReport is this node's own Report, as its heartbeats carry it.
func (c *Core) SelfReport() membership.Report
```

**Feeding the list:**
- On a ranked node, at `runRole` start and on each workload record:
  `records.Workloads`, then a `Spec` for each, with
  `Quadlet: quadlet.Quadlet(rec.File)`.
- On a worker, on each member list.
- A worker that has had no list since it started never calls `SetList`.

**The doctor task:**
- It runs `Engine.Checks` at once and every `DoctorInterval`.
- It stores the result for `heartbeatStatus`, and calls `SetChecks`.

- [ ] **Step 1: Write the failing tests**

```go
func TestRankedNodeRunsStoredWorkloads(t *testing.T)    // write a workload record -> fake engine gets Write + Start
func TestWorkerRunsMemberListWorkloads(t *testing.T)
func TestHeartbeatCarriesChecksAndStatuses(t *testing.T)
func TestRemovedCleansUpWorkloadsFirst(t *testing.T)    // fake engine's RemoveAll happens before the files are wiped
func TestWriteIfRefuses(t *testing.T)                   // cond error -> returned, nothing written
func TestConfigRequiresEngine(t *testing.T)
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/daemon/`
Expected: FAIL.

- [ ] **Step 3: Implement it**

- [ ] **Step 4: Run the tests to see them pass**

Run: `go test -race ./internal/daemon/ ./cmd/...`, then
`make remote-test HOST=<a test board>`.
Expected: PASS.

- [ ] **Step 5: Commit**

Commit message: `daemon: run the Doctor and the workload reconciler`.

### Task 9: The public API: WorkloadsService and the Doctor's checks on nodes

**Files:**
- Modify:
  - `proto/homestead/v1/public.proto`;
  - `internal/api/api.go`: register the service; `maxRequestBytes = 256 << 10`;
    the `Node` interface gains `WriteIf` and `SelfReport`;
  - `internal/api/policy.go`;
  - `internal/api/view.go`: `nodeOf` fills `checks`.
- Create: `internal/api/workloads.go` and `internal/api/workloads_test.go`.

**Interfaces:**
- Consumes: `records.Workloads`, `quadlet.*`, `Core.WriteIf`,
  `Core.SelfReport`, `Table().Peer`.
- Produces:

```proto
message DoctorCheck {
  string name = 1;
  bool ok = 2;
  string found = 3;
  string fix = 4;
  bool note = 5;
}
// Node: repeated DoctorCheck checks = 20; empty for a node not heard from

message WorkloadPort {
  uint32 host = 1;
  uint32 container = 2;
  string protocol = 3;
}
message WorkloadEnv {
  string key = 1;
  string value = 2;
}
message WorkloadFields {
  string image = 1;
  string command = 2;
  repeated WorkloadPort ports = 3;
  repeated WorkloadEnv environment = 4;
  WorkloadPlacement placement = 5;
}
message WorkloadSetting {
  uint32 line = 1;
  string section = 2;
  string key = 3;
  string value = 4;
}
message WorkloadProblem {
  uint32 line = 1;
  string message = 2;
}
message WorkloadSource {
  oneof source {
    WorkloadFields fields = 1;
    string file = 2;
  }
}
message WorkloadOnNode {
  string node_id = 1;
  string node_name = 2;
  string hostname = 3;
  WorkloadState state = 4;
  string detail = 5;
  google.protobuf.Timestamp running_since = 6;
  uint32 restarts = 7;
  google.protobuf.Timestamp next_start = 8;
}
message Workload {
  string name = 1;
  string version = 2;
  string file = 3;
  WorkloadFields fields = 4;
  repeated WorkloadSetting file_only = 5;
  repeated uint32 open_ports = 6;          // published TCP host ports
  repeated WorkloadOnNode nodes = 7;       // every APPROVED node, by name
}
message WorkloadsView {
  repeated Workload workloads = 1;         // by name
}

service WorkloadsService {
  rpc Create(WorkloadsServiceCreateRequest) returns (WorkloadsServiceCreateResponse);
  rpc Update(WorkloadsServiceUpdateRequest) returns (WorkloadsServiceUpdateResponse);
  rpc Remove(WorkloadsServiceRemoveRequest) returns (WorkloadsServiceRemoveResponse);
  rpc FieldsFromFile(WorkloadsServiceFieldsFromFileRequest) returns (WorkloadsServiceFieldsFromFileResponse);
  rpc FileFromFields(WorkloadsServiceFileFromFieldsRequest) returns (WorkloadsServiceFileFromFieldsResponse);
  rpc List(WorkloadsServiceListRequest) returns (WorkloadsServiceListResponse);
  rpc Watch(WorkloadsServiceWatchRequest) returns (stream WorkloadsServiceWatchResponse);
}
```

The request and response messages:

| Call | Request | Response |
|---|---|---|
| Create | `{name, source}` | `{version}` |
| Update | `{name, version, source}` | `{version}` |
| Remove | `{name}` | `{}` |
| FieldsFromFile | `{file}` | `{fields, file_only, problems}` |
| FileFromFields | `{fields, current_file}` | `{file, problems}` |
| List | `{}` | `{view}` |
| Watch | `{}` | a stream of `{view}` |

**Errors and versions:**

| Case | Code | Message |
|---|---|---|
| A name in use (Create) | `AlreadyExists` | `a container called X exists` |
| A stale version (Update) | `Aborted` | `this container changed since you opened it` |
| No such container (Update, Remove) | `NotFound` | |
| A definition with Problems | `InvalidArgument` | lists `line N: …` |

- `version` is an opaque string made from the record's `hlc.Stamp`. Equal
  stamps give equal strings.
- Create and Update with `fields` store `FileFromFields(fields, current)`.
  `current` is nil for Create, and the stored file for Update.

**Each node's state in the view:**
- This node: its state comes from `SelfReport`.
- A peer that is not connected: OFFLINE.
- A connected peer with no status for the container: NO_REPORT.
- Any other peer: its heartbeat's status.

**Policies:**
- Create, Update and Remove: `{Access: AccessWrite, Mutates: true}`.
- The rest: `{Access: AccessRead}`.

**Watch** follows `nodesService.Watch`: it subscribes, ticks every
`membership.Interval`, wakes on `KindWorkload`, node, token and session
records, and authorizes on each wake. It sends the whole view only when it
differs from the last one it sent (`proto.Equal`).

- [ ] **Step 1: Write the failing tests**

```go
func TestCreateFromFile(t *testing.T)
func TestCreateFromFieldsStoresGeneratedFile(t *testing.T)
func TestCreateRefusesNameInUse(t *testing.T)       // AlreadyExists
func TestUpdateStaleVersion(t *testing.T)           // Aborted
func TestRemoveMissing(t *testing.T)                // NotFound
func TestCreateWithProblems(t *testing.T)           // InvalidArgument naming the line
func TestFieldsFromFileProblems(t *testing.T)
func TestViewNodeStates(t *testing.T)               // self running, peer offline, connected peer no report
func TestViewOpenPorts(t *testing.T)                // whoami -> [8089]; hello -> []
func TestNodeChecks(t *testing.T)                   // self from SelfReport, peer from its heartbeat
func TestWatchSendsOnWorkloadWrite(t *testing.T)
func TestRequestLimit(t *testing.T)                 // a 200 KiB JSON body is accepted
// The existing check that every procedure has a policy must pass unchanged.
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/api/`
Expected: FAIL.

- [ ] **Step 3: Implement it, then run `make gen`**

- [ ] **Step 4: Run the tests to see them pass**

Run: `go test -race ./internal/api/ ./internal/daemon/`
Expected: PASS.

- [ ] **Step 5: Commit**

Commit message: `api: add WorkloadsService, and the Doctor's checks on
nodes`.

### Task 10: The command-line tool

**Files:**
- Create: `internal/cli/workloads.go` and `internal/cli/workloads_test.go`.
- Modify: `internal/cli/cli.go` (`commands`, `Usage`) and
  `internal/cli/remote.go` (a `workloads` client).

**Interfaces:**
- Consumes: `WorkloadsService` and `quadlet.NameFromFileName`.
- Produces:

| Command | Function |
|---|---|
| `workload add` | `c.addWorkload` |
| `workload list` | `c.listWorkloads` |
| `workload remove` | `c.removeWorkload` |

**`add FILE`:**
- The name comes from `NameFromFileName(filepath.Base(FILE))`.
- If `List` shows that name, it calls `Update` with the listed version and
  prints `Replaced container NAME.`.
- Otherwise it calls `Create` and prints `Added container NAME: one copy
  on every node with Podman.`.

**`remove NAME`** prints `Removed container NAME.`.

**`list`:**
- It prints the columns `NAME`, `IMAGE` and `NODES`.
- NODES reads `running on R of N nodes`, followed by
  `; <node>: <state> (<detail>)` for each node that is not running.
- With no containers it prints `No containers.`.

The `Usage` lines go after the `secret` group:

```
  homestead workload add FILE          run the container a quadlet .container file
                                       defines on every node; replaces one of the
                                       same name
  homestead workload list              list the containers, with their state on each node
  homestead workload remove NAME       stop and remove a container on every node
```

- [ ] **Step 1: Write the failing tests** using the harness in
  `internal/cli/harness_test.go`:
  - `TestWorkloadAddCreates`
  - `TestWorkloadAddReplaces`
  - `TestWorkloadAddRefusesBadFileName`
  - `TestWorkloadList`, with exact output for six running and one blocked
  - `TestWorkloadRemove`

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/cli/`
Expected: FAIL.

- [ ] **Step 3: Implement it**

- [ ] **Step 4: Run them to see them pass**

Run: `go test ./internal/cli/`
Expected: PASS.

- [ ] **Step 5: Commit**

Commit message: `cli: add workload add, list and remove`.

### Task 11: The page's plumbing, the Doctor tab, and health

**Files:**
- Modify:
  - `web/src/lib/api.ts`: a `workloads` client;
  - `web/src/lib/route.ts` and `route.test.ts`, whose `#/workloads` case
    changes;
  - `web/src/components/Frame.svelte`;
  - `web/src/lib/health.ts` and `health.test.ts`;
  - `web/src/routes/Overview.svelte` and `Overview.test.ts`;
  - `web/src/App.svelte`, to make the `WorkloadsStore`.
- Create:
  - `web/src/lib/workloads.svelte.ts` and `workloads.test.ts`;
  - `web/src/routes/Doctor.svelte` and `Doctor.test.ts`.

**Interfaces:**
- Produces:

```ts
// route.ts
| { page: "workloads" }
| { page: "workload"; name: string }
| { page: "workload-new" }
| { page: "workload-edit"; name: string }
| { page: "doctor" }
export function workloadHref(name: string): string      // "#/workloads/<encoded>"
export function workloadEditHref(name: string): string  // "#/workloads/<encoded>/edit"

// workloads.svelte.ts: like ClusterStore, over WorkloadsService.Watch
export class WorkloadsStore {
  view: WorkloadsView | undefined;
  live: boolean;
  error: string | undefined;
}

// health.ts
export function clusterHealth(view: ClusterView, workloads: WorkloadsView | undefined): Health
// Also counts the Doctor's problems on connected nodes (!ok && !note) and
// FAILED container states; never BLOCKED states, never notes.
```

- `#/workloads/new` is the editor. No container can be called `new`,
  because Task 1's `CheckName` refuses that name.
- The nav order is Overview, Nodes, Workloads, Doctor, Settings.
- The Overview gains its Doctor line, and the Doctor tab follows spec
  §6.8.

- [ ] **Step 1: Write the failing tests**
  - `route.test.ts`: each new route, and `#/workloads/new` is
    `workload-new`.
  - `health.test.ts`: one Doctor problem makes the status unhealthy; a
    note does not; a blocked state does not; a failed state does.
  - `Doctor.test.ts`:
    - a node with a failing check comes first and shows its fix;
    - an offline node shows "offline" and no results;
    - a note is shown as a note.
  - `Overview.test.ts`: `Doctor: all checks pass`, and `Doctor: 1 problem
    on 1 node`.
  - `workloads.test.ts`: the store takes a snapshot, and reconnects after
    an error (mirror `state.test.ts`).

- [ ] **Step 2: Run them to see them fail**

Run: `cd web && npm test`
Expected: FAIL.

- [ ] **Step 3: Implement it**

- [ ] **Step 4: Run the tests to see them pass**

Run: `cd web && npm test && npm run check`
Expected: PASS, with no warnings.

- [ ] **Step 5: Commit**

Commit message: `web: add the Doctor tab, the workloads store and
routes`.

### Task 12: The page: the Workloads list and a container's page

**Files:**
- Create:
  - `web/src/routes/Workloads.svelte` and `Workloads.test.ts`;
  - `web/src/routes/Workload.svelte` and `Workload.test.ts`;
  - `web/src/components/WorkloadDots.svelte`.
- Modify: `web/src/lib/format.ts` and `format.test.ts`, which get
  `upFor`; `Frame.svelte`, which gets the render branches.

**Interfaces:**
- Produces: `export function upFor(since: Timestamp, now: Date): string`,
  giving for example `3 h 12 min`, `12 min` or `40 s`.

**The list:**
- one row per container: name, image, dots, `running on R of N`, and a
  short note such as `1 failed` or `1 can't run`;
- a dot's `title` is `<node>: <state>`;
- the *New container* button links to `#/workloads/new`.

**A container's page:**
- The header holds the name, the image, `One copy on every node with
  Podman`, `running on R of N nodes`, and the *Edit* and *Remove* buttons.
- The node rows show state, *Up for*, *Restarts* and *Open*.
  - Open has one link per `open_ports` entry:
    `http://<hostname>.local:<port>/`.
  - A BLOCKED row links `#/doctor`.
  - A FAILED row shows its detail and `trying again in N s`, from
    `next_start`.
- Below are read-only Form and File tabs. The Form tab lists `file_only`.
- Remove opens a confirmation, built on `CallDialog` as `RemoveDialog` is.
  It names the container and the number of nodes it stops on, calls
  `Remove`, then goes to `#/workloads`.

- [ ] **Step 1: Write the failing tests**
  - `Workloads.test.ts`:
    - rows, dots and their titles;
    - `running on 6 of 7`;
    - the failed and blocked notes;
    - an empty list.
  - `Workload.test.ts`:
    - a row for each state;
    - Open links built from the hostname and port;
    - the blocked row links to the Doctor;
    - Remove confirms, then calls `Remove("whoami")`.
  - `format.test.ts`: `upFor`.

- [ ] **Step 2: Run them to see them fail**

Run: `cd web && npm test`
Expected: FAIL.

- [ ] **Step 3: Implement it**

- [ ] **Step 4: Run the tests to see them pass**

Run: `cd web && npm test && npm run check`
Expected: PASS.

- [ ] **Step 5: Commit**

Commit message: `web: add the Workloads list and the container page`.

### Task 13: The page: the form-and-file editor

**Files:**
- Create:
  - `web/src/routes/WorkloadEditor.svelte` and `WorkloadEditor.test.ts`;
  - `web/src/components/WorkloadForm.svelte`.
- Modify: `Frame.svelte`, which gets the render branches for
  `workload-new` and `workload-edit`.

**Interfaces:**
- Consumes: `FieldsFromFile`, `FileFromFields`, `Create`, `Update`, and
  the `WorkloadsStore` view, for the current file and version when editing.

The editor follows spec §6.8.

**Keeping the tabs in step:**
- The editor holds `file` and `fields` together. Switching tabs, or 500 ms
  after the last keystroke, calls the conversion for the tab that was
  edited.
- While `problems` is non-empty, the Form tab shows "Fix the file first"
  with the problems, and the File tab keeps the user's text unchanged.

**The templates:**
- *New* offers *Blank* (empty fields) and *Hello world*.
- The hello-world text is imported from `examples/hello.container` with
  Vite's `?raw`, so it exists once. Allow the path in `vite.config` if
  Vite's file-system rules need it.

**Other behaviour:**
- Dropping a `.container` file on the File tab loads its text. On *New*,
  the file's name fills the name field.
- Under Environment the editor shows: "Values here are not secret:
  anyone who can see this cluster can read them."
- *Save* calls `Create` or `Update` with the source of the tab in use, then
  goes to the container's page. An `Aborted` answer shows "This container
  changed since you opened it" with a *Reload* button.

- [ ] **Step 1: Write the failing tests** (mock the client):
  - `editing a field then opening File calls FileFromFields with the current file`
  - `typing in File then opening Form calls FieldsFromFile`
  - `a file with problems: Form says fix the file first; switching back keeps the text`
  - `Hello world template fills the File tab with the example`
  - `Save on new calls Create with name and source, then shows the container page`
  - `Save on edit calls Update with the version; Aborted offers Reload`
  - `the environment note is shown`

- [ ] **Step 2: Run them to see them fail**

Run: `cd web && npm test`
Expected: FAIL.

- [ ] **Step 3: Implement it**

- [ ] **Step 4: Run the tests to see them pass**

Run: `cd web && npm test && npm run check && cd .. && make build`
Expected: PASS, and the binary builds.

- [ ] **Step 5: Commit**

Commit message: `web: add the form-and-file container editor`.

### Task 14: Each node's Homestead version

Spec §6.11. This was added on 2026-12-09, after the plan was written. It
comes last because it extends Task 6's heartbeat, Task 8's
`SelfReport` and Task 9's `Node`.

**Files:**
- Create: `cmd/homestead/version.go`, `cmd/homestead/version_test.go`
- Modify:
  - `cmd/homestead/main.go`: read the version, log it at start, pass it in
    `daemon.Config`;
  - `proto/homestead/v1/peer.proto`: `Heartbeat.version`;
  - `proto/homestead/v1/public.proto`: `Node.version`;
  - `internal/membership/heartbeat.go`: `Report`, encode and decode;
  - `internal/membership/table.go`: `Peer.Version`;
  - `internal/daemon/core.go`: `Config.Version`, required like `Facts`,
    and carried in this node's `Report`;
  - `internal/api/view.go`: `nodeOf`;
  - wherever tests build a `daemon.Config`, such as
    `internal/clustertest/harness.go`;
  - `web/src/lib/format.ts` and `format.test.ts`;
  - `web/src/components/NodeRow.svelte` and `NodeRow.test.ts`;
  - `web/src/routes/NodeDetail.svelte` and `NodeDetail.test.ts`;
  - `web/src/testing/fixtures.ts`.

**Interfaces:**
- Consumes: `membership.Report` and its encoding (Task 6),
  `Core.SelfReport` (Task 8), and `api.Node`, whose `SelfReport` Task 9
  added.
- Produces:

```proto
// peer.proto, in Heartbeat. Empty from a daemon built before this field.
string version = 13; // the sender's build: Main.Version from runtime/debug.ReadBuildInfo
// public.proto, in Node.
string version = 21; // this node's own; a peer's, from its last heartbeat here; empty when not heard from, and for a PENDING node
```

```go
// cmd/homestead/version.go
// versionFrom returns info's main module version. It is an error when ok
// is false (the binary has no build information) or the version is empty.
func versionFrom(info *debug.BuildInfo, ok bool) (string, error)

// membership.Report and membership.Peer gain: Version string
// daemon.Config gains: Version string
```

```ts
// format.ts: how the page shows a node's version (spec §6.11).
export function version(v: string): { text: string; title: string | undefined }
// A pseudo-version matches /[-.]\d{14}-([0-9a-f]{12})(\+dirty)?$/:
// text is the hash's first 7 characters plus "+dirty" when present.
// Any other non-empty version is shown as it is. The title is the full
// version. "" gives { text: "version unknown", title: undefined }.
```

Decoding accepts an empty version. A version change is not a table
change (`OnChange`).

- [ ] **Step 1: Write the failing tests**

```go
func TestVersionFrom(t *testing.T)
// "v0.0.0-20261205205953-1e615bf69afa" and "(devel)" are returned as
// they are; ok false is an error; an empty Main.Version is an error
func TestHeartbeatCarriesVersion(t *testing.T) // encode -> decode equal; an empty version decodes as empty
func TestPeerHasVersion(t *testing.T)          // a peer's Version is its last heartbeat's
func TestConfigNeedsVersion(t *testing.T)      // daemon.New refuses a Config with no Version, as it does one with no Facts
func TestNodeVersion(t *testing.T)             // self: its own; a heard peer: its heartbeat's; an unheard peer and a PENDING node: ""
```

  - `format.test.ts`, `version`:
    - `v0.0.0-20261205205953-1e615bf69afa` gives `1e615bf`;
    - `v0.0.0-20261205205953-1e615bf69afa+dirty` gives `1e615bf+dirty`;
    - `v0.3.1-0.20261205205953-1e615bf69afa` gives `1e615bf`;
    - `v0.3.0` and `(devel)` are shown as they are;
    - `""` gives `version unknown`.
  - `NodeRow.test.ts`: the row shows the short version, with the full
    version as its title. A node with `""` shows `version unknown`.
  - `NodeDetail.test.ts`: the page shows `Homestead
    v0.0.0-20261205205953-1e615bf69afa`.

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./cmd/... ./internal/membership/ ./internal/daemon/ ./internal/api/ && (cd web && npm test)`
Expected: FAIL.

- [ ] **Step 3: Implement it, then run `make gen`**

- [ ] **Step 4: Run the tests to see them pass**

Run: `go test ./... && (cd web && npm test && npm run check) && make build && go version -m bin/homestead | grep 'mod.*szatmary/homestead'`
Expected: PASS, with no warnings. The last line shows the version the
daemon will report.

- [ ] **Step 5: Commit**

Commit message: `show each node's Homestead version on the page`.

---

### Task 15: Podman's reason for making no unit, and a refused file's leftover container

Spec §6.12, added on 2026-12-09 after the on-cluster run found both
problems.

**Files:**
- Create:
  - `internal/workload/podman/refusal.go` and `refusal_test.go`: the pure
    parse, built on every OS;
  - `internal/workload/podman/testdata/dryrun-*.txt`: the generator's
    standard error, as §6.12 quotes it.
- Modify:
  - `internal/workload/workload.go`: `Engine` and `UnitState`;
  - `internal/workload/reconciler.go` and `reconciler_test.go`;
  - `internal/workload/workloadtest/workloadtest.go` and its test;
  - `internal/workload/podman/engine_linux.go`, `engine_linux_test.go`
    and `engine_other.go`.

**Interfaces:**
- Consumes: the Engine, Reconciler and fake engine of Tasks 4, 5 and the
  final fix wave.
- Produces:

```go
// workload.Engine gains:

// Stop stops the container's unit if it is not inactive, and waits for
// the stop to end, as Remove does before it deletes the file.
Stop(ctx context.Context, name string) error

// Refusal returns, as the detail the page shows, why the engine made no
// unit of the container's file: in Podman's case, its generator's words
// from a dry run (§6.12). The reconciler calls it once per reload for a
// container whose unit is not found.
Refusal(ctx context.Context, name string) (string, error)

// workload.UnitState: Active is read also when Found is false, for a
// unit that systemd still runs from a file since refused or removed.
// It is "inactive" when systemd has no such unit.

// podman, refusal.go:

// refusal picks the reason for the file named name, at path, out of the
// standard error of the generator's dry run, by the rules of §6.12. It
// returns "" when the output gives no reason.
func refusal(stderr, name, path string) string
```

- **The engine's detail text** is in `podman`, not in the reconciler:
  - `Podman refused the file: <reason>`;
  - or `Podman's quadlet generator made no unit from the file, and its
    dry run gives no reason`.
- **The reconciler drops `noUnitDetail`.** When Refusal fails, the detail
  is `no unit was made from the file, and reading why failed: <error>`.
  The failure is logged like the engine's other per-container failures.
- **The generator's path** is a field of `engine`, so that tests can point
  it at a script. It defaults to
  `/usr/lib/systemd/system-generators/podman-system-generator`. The dry
  run has a 30 s bound.

- [ ] **Step 1: Write the failing tests**

```go
// refusal_test.go, table-driven over testdata files:
// - "converting" with and without the quadlet-generator[PID] prefix
//   gives "unsupported key 'Memory' in group 'Container'", its trailing
//   " in <path>" removed;
// - "error loading \"<path>\", file contains line 1: …" gives
//   "file contains line 1: …";
// - two lines naming the file are joined with "; ";
// - the "not a fully qualified image name" warning, which names the file
//   without quotes, is no reason;
// - no line naming the file: the other lines that are neither "Loading
//   source unit file" nor "Warning:", joined with "; ";
// - nothing at all: "".
func TestRefusal(t *testing.T)

// reconciler_test.go:
func TestNotFoundShowsTheRefusal(t *testing.T)        // the detail is Refusal's; Refusal is called once over several passes, and again after the file changes and the engine reloads
func TestRefusalErrorIsTheContainersFailure(t *testing.T) // detail "no unit was made from the file, and reading why failed: …", logged once
func TestRefusedFileStopsTheOldContainer(t *testing.T)    // not found, Active "active": Stop is called, the status is failed with the refusal
func TestNotFoundAndInactiveIsNotStopped(t *testing.T)    // no Stop call

// engine_linux_test.go:
func TestStateOfARunningUnitWithNoFile(t *testing.T)   // LoadState not-found, ActiveState active: Found false, Active "active"
func TestRemoveStopsARunningUnitWithNoFile(t *testing.T) // StopUnit is called, then the file is deleted
func TestRefusalRunsTheGeneratorsDryRun(t *testing.T)  // a script at the generator's path prints a converting line to stderr and exits 1: the detail is "Podman refused the file: …"
func TestRefusalWithNoGenerator(t *testing.T)          // no file at the path: an error that names the path
```

- The fake engine models a unit with no file that still runs. Its own
  test covers Stop and Refusal.

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/workload/...`
Expected: FAIL.

- [ ] **Step 3: Implement it**

- [ ] **Step 4: Run the tests to see them pass**

Run: `go test -race ./internal/workload/... && GOOS=linux go vet ./... && make remote-test HOST=<a test board>`
Expected: PASS.

- [ ] **Step 5: Commit**

Commit message: `workload: show Podman's reason for making no unit, and stop a refused file's container`.

---

### Task 16: Doctor fixes a node can run, and the runner

Spec §6.13: which fixes have commands, the account and sudo, the run, and
the wire. The calls that start and read a run come in Task 17.

**Files:**
- Create: `internal/fixrun/fixrun.go` and `fixrun_test.go`.
- Modify:
  - `internal/doctor/doctor.go` and `doctor_test.go`: `Check.Run` and
    `CommandLine`;
  - `internal/workload/podman/files.go` and `files_test.go`: the
    commands for the install fixes;
  - `proto/homestead/v1/peer.proto`: `HeartbeatCheck.run`;
  - `proto/homestead/v1/public.proto`: `DoctorCheck.run`;
  - `internal/membership/heartbeat.go` and its test: encode and decode;
  - `internal/api/view.go` (or wherever `DoctorCheck` is converted), and
    its test.

**Interfaces:**
- Consumes: `doctor.Check` (Task 4), the heartbeat's checks (Task 6), and
  the API's `DoctorCheck` (Task 9).
- Produces:

```go
// doctor:
type Check struct {
	// … as now, plus:
	// Run is the commands that run the fix on the node, in order, each an
	// argument list run with no shell; empty when the node cannot run the
	// fix itself (spec §6.13).
	Run [][]string
}
// CommandLine returns args as one line a POSIX shell reads back as args:
// a word with anything but letters, digits and -_./=:@+, is single-quoted.
func CommandLine(args []string) string

// fixrun:
type Account struct {
	Root bool   // the daemon runs as root: os.Geteuid() == 0
	Name string // the account's name, for messages
	Sudo string // the sudo command's path; "" when the node has none
}
type Config struct {
	Account     Account
	Timeout     time.Duration // 30 * time.Minute
	OutputLimit int           // 64 << 10
	Done        func()        // called as each run ends: the daemon runs the Doctor at once
	Log         *slog.Logger
	Clock       clock.Clock
}
type Outcome int // Started, PasswordNeeded, PasswordRefused, Busy
// New returns a Runner. Its runs live until they end or base ends, not
// until any caller's ctx does.
func New(base context.Context, cfg Config) *Runner
// Start starts check's fix, which it refuses (an error) if check passes
// or has no Run. ctx bounds only the sudo checks made before the start.
// caller is the address the call came from, for the log.
func (r *Runner) Start(ctx context.Context, check doctor.Check, password, caller string) (Outcome, error)
// Latest returns the latest run, and false if there has been none.
func (r *Runner) Latest() (Run, bool)
type Run struct {
	Check     string
	Commands  []string  // CommandLine of each
	Started   time.Time
	Ended     time.Time // zero while it runs
	ExitCode  int       // the failed command's; 0 when every one succeeded
	Err       string    // a command that could not be started, or the time limit
	Output    string    // the last OutputLimit bytes, valid UTF-8
	Truncated bool      // earlier output was dropped
}
```

- **Wire.**
  - `peer.proto`: `message HeartbeatCommand { repeated string args = 1; }`
    and `repeated HeartbeatCommand run = 6` in `HeartbeatCheck`. Decoding
    refuses a command with no args.
  - `public.proto`: `repeated string run = 6` in `DoctorCheck`, each
    command as `doctor.CommandLine`.
- **Killing a run.** A run's commands run in their own process group.
  The time limit, or `base` ending, kills the group, so apt's children die
  too.
- **The password.**
  - It goes only to sudo's standard input. A command's standard input is
    otherwise empty.
  - It never appears in a log, an error, or the output.

- [ ] **Step 1: Write the failing tests**

```go
// doctor_test.go
func TestCommandLine(t *testing.T) // ["apt-get","install","-y","podman"] -> "apt-get install -y podman"; ["sh","-c","a b"] -> "sh -c 'a b'"; a word with ' -> quoted with '\''; "" -> "''"

// files_test.go: the install fixes' Run
// Debian family -> [["apt-get","update"],["env","DEBIAN_FRONTEND=noninteractive","apt-get","install","-y","podman"]]
// Fedora -> [["dnf","install","-y","podman"]]; elsewhere, too old, broken -> no Run

// heartbeat_test.go: a check's Run survives encode -> decode; a command with no args is refused

// fixrun_test.go. Commands are sh scripts in t.TempDir(). sudo is a fake
// script that checks its arguments and its stdin, so no test needs root
// or a real sudo:
func TestRunAsRoot(t *testing.T)               // the commands run in order, with "$ <command>" lines; Latest shows the end and exit 0; Done is called
func TestRunStopsAtTheFirstFailure(t *testing.T) // exit code 3; the next command never runs
func TestRefusesAPassingCheckOrNoRun(t *testing.T)
func TestOneRunAtATime(t *testing.T)           // a second Start while one runs: Busy
func TestTimeLimitKillsTheGroup(t *testing.T)  // a command whose child sleeps: both die; Err says the time limit
func TestOutputLimit(t *testing.T)             // only the last OutputLimit bytes, Truncated; invalid UTF-8 made valid
func TestSudoWithoutPassword(t *testing.T)     // not root, fake sudo -n true succeeds: each command runs as "sudo -n -- …"
func TestSudoNeedsAPassword(t *testing.T)      // no password: PasswordNeeded, nothing runs
func TestSudoRefusesThePassword(t *testing.T)  // PasswordRefused, nothing runs
func TestSudoWithPassword(t *testing.T)        // the password reaches the fake sudo's stdin for the check and for each command, and appears nowhere in Latest or the log
func TestNotRootAndNoSudo(t *testing.T)        // an error naming the account
func TestCallerCancelDoesNotStopTheRun(t *testing.T) // Start's ctx ends: the run goes on to its end
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/doctor/ ./internal/fixrun/ ./internal/workload/... ./internal/membership/ ./internal/api/`
Expected: FAIL.

- [ ] **Step 3: Implement it, then run `make gen`**

- [ ] **Step 4: Run the tests to see them pass**

Run: `go test -race ./... && GOOS=linux go vet ./... && make remote-test HOST=<a test board>`
Expected: PASS.

- [ ] **Step 5: Commit**

Commit message: `doctor: fixes a node can run, and the runner that runs them`.

---

### Task 17: RunFix and FixRun, from the API to the node

Spec §6.13, "How the call reaches the node".

**Files:**
- Modify:
  - `proto/homestead/v1/public.proto`: `NodesService.RunFix` and
    `NodesService.FixRun`;
  - `proto/homestead/v1/peer.proto`: `PeerService.RunFix` and
    `PeerService.FixRun`;
  - `internal/api/policy.go`, `nodes.go`, and `api.go`'s `Node`
    interface, with their tests;
  - `internal/daemon`: the runner on `Core`, the peer handlers, calling a
    peer by node id, the Doctor running again when a run ends
    (`workloads.go`'s `runDoctor`), `Config.FixAccount`;
  - `cmd/homestead/main.go`: fill `Config.FixAccount` from the OS
    (`os.Geteuid`, `os/user`, `exec.LookPath("sudo")`);
  - `internal/clustertest/harness.go` and a new integration test.

**Interfaces:**
- Consumes: `fixrun` (Task 16), the Forwarder and policies (`api`), and
  `Core.peerClient`.
- Produces:

```proto
// public.proto
rpc RunFix(NodesServiceRunFixRequest) returns (NodesServiceRunFixResponse);
rpc FixRun(NodesServiceFixRunRequest) returns (NodesServiceFixRunResponse);
message NodesServiceRunFixRequest { string node_id = 1; string check = 2; string password = 3; }
message NodesServiceRunFixResponse {
  FixOutcome outcome = 1;
  string account = 2; // set with PASSWORD_NEEDED and PASSWORD_REFUSED
}
enum FixOutcome { FIX_OUTCOME_UNSPECIFIED = 0; FIX_OUTCOME_STARTED = 1; FIX_OUTCOME_PASSWORD_NEEDED = 2; FIX_OUTCOME_PASSWORD_REFUSED = 3; FIX_OUTCOME_BUSY = 4; }
message NodesServiceFixRunRequest { string node_id = 1; }
message NodesServiceFixRunResponse { FixRun run = 1; } // unset: no run since the node's daemon started
message FixRun {
  string check = 1;
  repeated string commands = 2;
  google.protobuf.Timestamp started = 3;
  google.protobuf.Timestamp ended = 4; // unset while it runs
  int32 exit_code = 5;
  string error = 6;
  string output = 7;
  bool truncated = 8;
}
// peer.proto: PeerService.RunFix and PeerService.FixRun carry the same
// fields, but for node_id.
```

```go
// api/policy.go
pbconnect.NodesServiceRunFixProcedure: {Access: AccessSession},
pbconnect.NodesServiceFixRunProcedure: {Access: AccessSession},

// daemon.Config gains FixAccount fixrun.Account. It is required (New
// refuses a Config without it): a zero Account (Root false, no Sudo)
// would only refuse every fix, which is a configuration error.
```

- **Errors.**
  - An unknown node: NotFound.
  - A node that is not connected: Unavailable, "<name> is offline".
  - A check that passes now, or has no commands: FailedPrecondition, with
    the runner's message.
  - A peer's error comes back with its code and message.
- **The password** goes into no log, including the API's and the
  Forwarder's.
- **The Doctor runs again** when a run ends: `Done` wakes `runDoctor`,
  which then runs at once, as at start.

- [ ] **Step 1: Write the failing tests**

```go
// api: the policies; RunFix and FixRun with a fake Node: the node id is
// parsed, unknown -> NotFound, the outcome and account come back.
func TestRunFixPolicy(t *testing.T) // a read or write token is refused; the session cookie is allowed; an open cluster is allowed

// daemon:
func TestRunFixOnThisNode(t *testing.T)    // a fake engine's failed check with Run ["sh","-c","echo fixed"]: STARTED; FixRun shows "$ sh -c 'echo fixed'" and "fixed", and ends with exit 0; the Doctor ran again
func TestRunFixRefusesAPassingCheck(t *testing.T)
func TestRunFixUnknownCheck(t *testing.T)

// clustertest: three nodes, FixAccount Root true:
func TestRunFixOnAnotherNode(t *testing.T) // RunFix through node A's API for node C: C runs it, A's FixRun shows C's output
func TestRunFixThroughAWorker(t *testing.T) // through a worker's API: forwarded to the leader, which calls the target
func TestRunFixOnAnOfflineNode(t *testing.T) // Unavailable
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./internal/api/ ./internal/daemon/ ./internal/clustertest/`
Expected: FAIL.

- [ ] **Step 3: Implement it, then run `make gen`**

- [ ] **Step 4: Run the tests to see them pass**

Run: `go test -race ./... && GOOS=linux go vet ./... && make build`
Expected: PASS.

- [ ] **Step 5: Commit**

Commit message: `api: run a Doctor fix on a node, and read its run`.

---

### Task 18: The page: the version and the Run button on the Doctor tab

Spec §6.13, "The page", and §6.8's Doctor tab.

**Files:**
- Create: `web/src/components/FixRun.svelte`, for the button, the
  confirmation, the password field and the output.
- Modify:
  - `web/src/routes/Doctor.svelte` and `Doctor.test.ts`;
  - `web/src/testing/fixtures.ts`;
  - `web/src/lib/doctor.ts`, if the run's state belongs there.

**Interfaces:**
- Consumes: `DoctorCheck.run`, `Node.version` and `format.version` (Task
  14), and `NodesService.RunFix` and `FixRun` (Task 17).
- **Copy:**
  - The button: `Run on <node name>`.
  - The confirmation: `Run these commands on <node name>?`, followed by
    each command on its own line.
  - Password needed: `<node name>'s Homestead runs as <account>, and sudo
    needs its password.`
  - Password refused: `sudo refused that password.`
  - Busy: the run already going is shown.
  - The end: `finished`, or `failed with exit code N`. With an error, the
    error instead.
- **Polling.** `FixRun` is called every second while the run goes on,
  and stops once it has ended or the page leaves the Doctor.

- [ ] **Step 1: Write the failing tests**
  - `Doctor.test.ts`:
    - each node's heading shows its short version, with the full version
      as its title; `""` shows `version unknown`;
    - a failed check with `run` has the button, and one without has none;
    - confirming calls `RunFix` with the node id and the check's name, and
      declining calls nothing;
    - `PASSWORD_NEEDED` shows the password field naming the account, and
      submitting calls `RunFix` again with the password;
    - `PASSWORD_REFUSED` says so, and keeps the field;
    - a started run polls `FixRun`, shows the output, then `finished`, and
      stops polling;
    - exit code 100 shows `failed with exit code 100`;
    - `BUSY` shows the run already going.

- [ ] **Step 2: Run them to see them fail**

Run: `cd web && npm test`
Expected: FAIL.

- [ ] **Step 3: Implement it**

- [ ] **Step 4: Run the tests to see them pass**

Run: `cd web && npm test && npm run check && cd .. && make build`
Expected: PASS, with no warnings.

- [ ] **Step 5: Commit**

Commit message: `web: the version and a Run button on the Doctor tab`.

---

## After the last task: the test cluster

The controller does this itself, after the final whole-branch review. It
is spec §8, "On the test cluster", steps 1 to 9.

**Build and deploy:**
1. Build with `make web`, then `make cross`.
2. Deploy one build to all seven nodes together: arm64 to the boards and
   the arm64 workstation, amd64 to the amd64 node. Use the scratchpad's deploy script for the
   boards, and `install -o root -g root -m 0755` plus
   `systemctl restart homestead` on the other two.

**Check:**
- Take screenshots with the headless-browser checklist script. Reinstall
  its `node_modules` first if the scratchpad was cleared.
- Record, among the results:
  - whether the whoami Open link answers on the node with Docker (the
    known gap in spec §6.10);
  - the checksums of the quadlet directories before and after.
