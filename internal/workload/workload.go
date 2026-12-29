// Package workload runs this node's containers: its Reconciler makes the
// node's Engine run the containers the cluster's workload records ask for,
// and reports the state of each (spec §6.4). The Engine is what runs them;
// package workload/podman is the one this slice has, Podman with systemd.
package workload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/quadlet"
)

// LinuxOnly says why a node that is not Linux runs no containers: its
// engine's error and its Doctor note, and the leader's reason for placing no
// copy there.
const LinuxOnly = "containers run on Linux nodes only, for now"

// State is the state of a container on a node, as the node reports it.
type State int

const (
	// StateRunning: its unit is active.
	StateRunning State = iota + 1
	// StateStarting: its unit is activating, which includes pulling its
	// image.
	StateStarting
	// StateStopped: its unit is inactive, and a pass starts it; or the
	// container is stopped (Spec.Stopped), and none does.
	StateStopped
	// StateFailed: its unit failed, or the node could not run it; the
	// Detail says why.
	StateFailed
	// StateBlocked: the node cannot run containers; the Detail names the
	// reason.
	StateBlocked
)

// String returns the state's name: running, for one.
func (s State) String() string {
	switch s {
	case StateRunning:
		return "running"
	case StateStarting:
		return "starting"
	case StateStopped:
		return "stopped"
	case StateFailed:
		return "failed"
	case StateBlocked:
		return "blocked"
	}
	return fmt.Sprintf("State(%d)", int(s))
}

// Status is what a node reports of one of its containers.
type Status struct {
	Name         string
	State        State
	Detail       string    // why it failed, or is blocked
	RunningSince time.Time // set when running
	Restarts     int       // how often it stopped or failed and was started again, since the daemon started on the node
	NextStart    time.Time // set when failed and its unit is to be started again
	Web          []WebPage // the web pages that answer now; only when running
}

// Spec is a container the node is to run. Its Quadlet is the stored file
// through quadlet.Quadlet, each secret its Secret= lines name renamed to the
// Podman secret of its value ID (PodmanSecretName).
type Spec struct {
	Name    string
	Quadlet []byte
	Ports   []quadlet.HostPort      // the host ports its file publishes
	Devices []devices.Share         // the shares its file names in Device=
	Local   []string                // the paths in the container of its Local folders, in file order
	Network []quadlet.NetworkFolder // its Network folders, in file order
	Cluster []string                // the paths in the container of its Cluster folders, in file order
	Secrets []SecretUse             // the secrets its file names in Secret=, in file order
	Web     []quadlet.WebTarget     // where to look for its web pages
	Created time.Time               // when the container was created: its Local folders, and copies of its Cluster ones, are this creation's
	Stopped bool                    // it isn't to run, though the node keeps its place, folders and logs
	Group   string                  // its group, whose members share a network; "" for none
	// NetworkOf is the member of its group whose network it uses, or "" for
	// none: it runs only while that one does.
	NetworkOf string
	// Restarted is when the user last called for a restart; zero if never.
	// The node restarts it if that is later than its last start's (LogRecord).
	Restarted hlc.Stamp
}

// LogRecord says whose lines a container's log files hold: those of the
// container created at Created, which was given the values of Secrets. A
// start keeps it beside the files (Engine.Start); it holds no value.
type LogRecord struct {
	Created time.Time
	Secrets []SecretUse
	// Mixed is whether the container's file may have named other secrets
	// since that start (Engine.Write): systemd's own restart may have given
	// the container their values, and the log files hold them.
	Mixed bool
	// Restarted is the latest one that the node had taken in by that start,
	// though the Spec's was an earlier one: a leader that missed the last
	// Restart gives that. It says nothing of the lines.
	Restarted hlc.Stamp
}

// MayMix says whether a file of s, in place of the one there, puts the log
// files that l is the record of in doubt (Mixed): they have no record, or
// one of other secrets.
func (l *LogRecord) MayMix(s Spec) bool { return l == nil || !slices.Equal(l.Secrets, s.Secrets) }

// equal says whether l and o are of the same lines.
func (l LogRecord) equal(o LogRecord) bool {
	return l.Created.Equal(o.Created) && slices.Equal(l.Secrets, o.Secrets) && l.Mixed == o.Mixed
}

// logRecord is the LogRecord of a start of s.
func (s Spec) logRecord() LogRecord {
	return LogRecord{Created: s.Created, Secrets: s.Secrets, Restarted: s.Restarted}
}

// toRun returns the containers of list that aren't stopped.
func toRun(list []Spec) []Spec {
	return slices.DeleteFunc(slices.Clone(list), func(s Spec) bool { return s.Stopped })
}

// SecretUse is a secret a container names: the container gets its value in
// the environment variable Target, or, if File, in a read-only file at the
// path Target, with Mode. ValueID is the ID of the secret's value that the
// node knows, which names the Podman secret that the container's file names
// (PodmanSecretName): a new value has a new ID, and so is a new file, which
// starts the container again, with it.
type SecretUse struct {
	Name, Target, ValueID string
	File                  bool   // the value is a file's at Target, not a variable's
	Mode                  uint32 // a file's mode
}

// PodmanSecretName is the name of the Podman secret through which a
// container gets the secret name's value valueID: "homestead-" and the first
// 32 hex digits of the SHA-256 of name, a NUL and valueID. Podman's names
// hold no "/", which a secret's may, and each value is a Podman secret of
// its own.
func PodmanSecretName(name, valueID string) string {
	sum := sha256.Sum256([]byte(name + "\x00" + valueID))
	return podmanSecretPrefix + hex.EncodeToString(sum[:16])
}

// podmanSecretPrefix begins the name of each Podman secret Homestead makes.
const podmanSecretPrefix = "homestead-"

// podmanSecretName matches each name PodmanSecretName gives.
var podmanSecretName = regexp.MustCompile(`^` + podmanSecretPrefix + `[0-9a-f]{32}$`)

// IsPodmanSecretName says whether name is one PodmanSecretName gives: that
// of a Podman secret Homestead made, which no one else's is.
func IsPodmanSecretName(name string) bool {
	return podmanSecretName.MatchString(name)
}

// SecretValues looks up the values of the secrets this node's containers
// name, as this node can have them now, and keeps none.
type SecretValues interface {
	// Value returns the value of the secret name, and the ID of that value,
	// which may be newer than the one the node's list names; or why it
	// can't, which never holds a value. An error that wraps a
	// *ValueLostError says the value is lost for good; any other may pass.
	Value(ctx context.Context, name string) (value []byte, valueID string, err error)
}

// ValueLostError is a lookup's error (SecretValues.Value) for a value that
// is lost for good, as one the store no longer holds, which only setting the
// secret again mends. Words say so, naming the secret, and hold no value: a
// container whose run failed shows them.
type ValueLostError struct {
	Words string
}

func (e *ValueLostError) Error() string { return e.Words }

// Folders returns the paths in the container of every folder s has, Local,
// Network, then Cluster, which the storage-client mounts.
func (s Spec) Folders() []string {
	paths := slices.Clone(s.Local)
	for _, r := range s.Network {
		paths = append(paths, r.Path)
	}
	return append(paths, s.Cluster...)
}

// StorageState is how a container's folders stand on this node.
type StorageState struct {
	Ready  bool      // every folder is mounted
	Detail string    // why they aren't, as the page shows it
	Since  time.Time // when they were last mounted: a container started before is restarted
}

// Storage mounts the folders of this node's containers.
type Storage interface {
	// Mount has this node mount the folders of each container in list that
	// keeps some and isn't stopped, and unmount any other, and returns the
	// state of each such container, by name, and of no other. A stopped
	// container's folders are kept. Its error is the node's: none of the
	// containers' states is known.
	Mount(ctx context.Context, list []Spec) (map[string]StorageState, error)
}

// lowPorts returns the ports of s below start, ascending, without repeats.
func (s Spec) lowPorts(start uint16) []uint16 {
	var low []uint16
	for _, p := range s.Ports {
		if p.Port < start {
			low = append(low, p.Port)
		}
	}
	slices.Sort(low)
	return slices.Compact(low)
}

// LowPorts is the Doctor's check of the host ports specs publish against
// start, the lowest port a process without root may listen on: it fails,
// naming the containers that publish one below it, which cannot start until
// sudo homestead fix lowers the limit.
func LowPorts(specs []Spec, start uint16) doctor.Check {
	low := map[string][]uint16{} // by container
	for _, s := range specs {
		if ports := s.lowPorts(start); len(ports) > 0 {
			low[s.Name] = ports
		}
	}
	if len(low) == 0 {
		return doctor.Check{Name: "Low ports", OK: true, Found: strconv.Itoa(int(start))}
	}
	names := slices.Sorted(maps.Keys(low))
	parts := make([]string, len(names))
	for i, name := range names {
		words := []string{name}
		for _, p := range low[name] {
			words = append(words, strconv.Itoa(int(p)))
		}
		parts[i] = strings.Join(words, " ")
	}
	return doctor.Check{
		Name:       "Low ports",
		Found:      fmt.Sprintf("ports below %d: %s", start, strings.Join(parts, ", ")),
		Fix:        doctor.FixCommand,
		Containers: names,
	}
}

// UnitState is what systemd says of a container's unit.
type UnitState struct {
	Found           bool      // false if the unit has no file: Podman's quadlet generator made none of the container's, or it is gone
	Active          string    // systemd's ActiveState: "active", "activating", "inactive", "failed", …; read when Found is false too, since systemd keeps running a unit from a file since refused or removed; "inactive" if systemd has no such unit
	Result          string    // systemd's Result: "exit-code", for one
	ActiveSince     time.Time // systemd's ActiveEnterTimestamp
	SystemdRestarts int       // systemd's NRestarts: its own restarts of the unit, under the file's Restart=
	ExitStatus      int       // systemd's ExecMainStatus: the exit status of the unit's main process; 125 is Podman's own failure
	// MainStarted is whether the unit's main process started in its last
	// run. It didn't if an ExecStartPre= failed: ExitStatus, which systemd
	// resets at each start, is then 0, and says nothing.
	MainStarted bool
	// InvocationID is systemd's InvocationID of the unit's last run, 32
	// lowercase hex digits: all zeros, or "", if the unit never ran.
	InvocationID string
}

// Needs is what a container's file needs that only the node's list gives
// (Engine.Needs). With no list yet, a container whose file needs either is
// not started.
type Needs struct {
	// Folders is whether the file binds folders: only the list says what
	// to mount at them.
	Folders bool
	// Secrets is whether the file names a secret, or has secret files:
	// Podman's lookup, or homestead secret-file, gets a value from the
	// daemon only once the node has its list.
	Secrets bool
	// NetworkOf is the container whose network the file has it use, or "":
	// it is not started unless that one runs.
	NetworkOf string
}

// Refusal is why the engine made no unit of a container's file.
type Refusal struct {
	Detail string // why, as the page shows it; never ""
	// Elsewhere says the reason is a problem outside the container's file,
	// such as someone else's file that Podman cannot read: once that is
	// fixed, a reload makes the unit, with no change to the file.
	Elsewhere bool
}

// Refusals gives the Refusal of the container name, from one reading of
// every file (Engine.Refusals).
type Refusals func(name string) Refusal

// ErrForeignFile refuses to overwrite a file that Homestead did not write.
var ErrForeignFile = errors.New("workload: a file Homestead did not write has this container's name")

// ErrImageUsed is RemoveOldImages' error for an image that something uses.
var ErrImageUsed = errors.New("the image is in use")

// OldImage is an image a node's engine keeps that nothing uses.
type OldImage struct {
	ID      string   // 64 hex digits
	Names   []string // with their tags; none once another image took its tag
	Size    int64    // in bytes, the layers it shares with other images included
	Created time.Time
}

// Engine runs containers on this node, each from a file Homestead writes,
// as a unit the engine makes of it. Each method that takes a container's
// name finds its file and its unit by it.
type Engine interface {
	// OldImages returns the images the engine keeps that nothing uses, the
	// largest first: no container of the engine's was made from one, running
	// or not, keep, fully qualified references, names none, by tag or by
	// digest, and none is Homestead's own.
	OldImages(ctx context.Context, keep []string) ([]OldImage, error)
	// RemoveOldImages deletes the images ids, by OldImage.ID, that OldImages
	// returns now, in order, until one fails; one named twice counts once.
	// One the engine has no image of is passed over, and returned; if one is
	// there but not old, it deletes none, and its error wraps ErrImageUsed.
	// Once it deletes, ctx's end doesn't stop it.
	RemoveOldImages(ctx context.Context, keep, ids []string) (notFound []string, err error)
	// PullImage downloads image, a fully qualified reference, unless the
	// engine has it already: nothing that runs is changed. Its error, unless
	// ctx ended, is the last line the engine wrote.
	PullImage(ctx context.Context, image string) error
	// ImageDigests returns, for each of Homestead's containers that exists on
	// this node, by its name, the digests of the image it was made from, as
	// its registries give them: the image's own, and that of the index it was
	// pulled by. It has none if the engine knows of none, as for an image no
	// registry gave.
	ImageDigests(ctx context.Context) (map[string][]string, error)
	// PullClusterImagesFrom has the node's containers pull the images of the
	// cluster's own registry from addr, a loopback host:port, from their next
	// pull on: nothing that runs is changed.
	PullClusterImagesFrom(addr string) error
	// Checks runs the Doctor's checks of what the engine needs on this node.
	Checks(ctx context.Context) []doctor.Check
	// Installed returns the names of the containers whose files Homestead
	// wrote.
	Installed(ctx context.Context) ([]string, error)
	// Needs says what the container's file, as installed, needs that only
	// the node's list gives: what a pass with no list yet knows of it
	// (Reconciler). A missing file needs nothing.
	Needs(ctx context.Context, name string) (Needs, error)
	// Write writes the file of s, unless it holds that already: changed
	// says whether it did. A file that Homestead did not write is not
	// overwritten: it is an error wrapping ErrForeignFile. Before a file
	// takes the place of another, the record of the container's logs is made
	// Mixed if it should be (LogRecord.MayMix), on the disk too: it outlasts
	// this daemon, until a start.
	Write(ctx context.Context, s Spec) (changed bool, err error)
	// Remove stops the container's unit if it is not inactive, then deletes
	// its file. It may run for several containers at once (RemoveAll).
	Remove(ctx context.Context, name string) error
	// Uninstall is Remove, but it keeps the container's logs and their
	// record: once the engine reloads, nothing starts the container, not a
	// reboot either, until its file is written again.
	Uninstall(ctx context.Context, name string) error
	// Stop stops the container's unit if it is not inactive, and waits for
	// the stop to end, as Remove does before it deletes the file.
	Stop(ctx context.Context, name string) error
	// Reload makes the engine take in the files as they are now, making a
	// unit of each.
	Reload(ctx context.Context) error
	// Start starts the container's unit, with new log files, and keeps
	// record beside them; if it is nil, as before the node has its list, the
	// record of the last start stays. At no moment, though the machine
	// stops, does a record stand beside an earlier run's files. If restart is
	// true, it first stops the unit, if it is not inactive, and waits for
	// that, so that nothing of the old run writes to them; if the stop
	// fails, it changes and starts nothing. It returns once the start is
	// queued, and does not wait for its result, which may take minutes while
	// an image downloads: State says how the start goes.
	Start(ctx context.Context, name string, restart bool, record *LogRecord) error
	// LogRecord returns the record kept beside the container's log files;
	// nil if there is none.
	LogRecord(name string) (*LogRecord, error)
	// State reads the container's unit.
	State(ctx context.Context, name string) (UnitState, error)
	// FailedRun says why run, the last of the container's unit, failed: the
	// last lines, at most 10 and 2 KiB in all, that Podman and the unit's
	// other commands wrote, if the main process did not start or ended with
	// status 125, 126 or 127, which are Podman's own; or "exit status N"
	// and the last lines of the container's own output (spec §5.11). If the
	// log has no line: "did not start", or "exit status N" alone. It is an
	// error if the log cannot be read.
	FailedRun(ctx context.Context, name string, run UnitState) ([]string, error)
	// OpenLog opens the container's two log files, as they are now: of what
	// they hold, the RunLog reads the last tail lines in all, Podman's
	// first, or from the start if tail is negative. Its error wraps
	// fs.ErrNotExist if the container has none, as before its first start.
	OpenLog(name string, tail int) (RunLog, error)
	// ResumeLog is OpenLog, but reads on from where another RunLog of the
	// container was at from, its Position: no line it had read is given
	// again, and one it had read a part of is given whole. If Podman has
	// started the container's own log over since, the first Read says that
	// lines were skipped. It is ErrOtherRun if a start has.
	ResumeLog(name string, from LogPosition) (RunLog, error)
	// PortStart is the lowest port that a process without root may listen
	// on; 0 where there is no such limit.
	PortStart(ctx context.Context) (uint16, error)
	// DevicesCheck is the Doctor's check of shares, the devices the node's
	// containers use: whether each is here and the device group can open
	// it. It is shown only if there are shares; failing names those that
	// fail it, in order.
	DevicesCheck(ctx context.Context, shares []devices.Share) (check doctor.Check, failing []string, shown bool)
	// StartStorageClient makes the storage-client run as a unit of its own,
	// which holds the mounts of the containers' folders (Storage): it writes
	// the unit, reloading if it changed, and starts it if it isn't running.
	// One that runs is left running, whatever program it runs. It returns
	// once the client answers, or at once for a unit already activating,
	// which it leaves to systemd.
	StartStorageClient(ctx context.Context) error
	// StorageClientOutdated reports whether the storage-client runs, and runs
	// another program than this one, as after an update.
	StorageClientOutdated(ctx context.Context) (bool, error)
	// RestartStorageClient stops the storage-client, and each container bound
	// to it, and starts it. It returns once the client that runs this program
	// answers: what the client says is then never the old one's, whose mounts
	// are going.
	RestartStorageClient(ctx context.Context) error
	// Refusals reads why the engine made no unit of each file as the files
	// are now: in Podman's case, from one dry run of its generator, which
	// reads them all (spec §6.12). Its answer gives a reason for any
	// container, never "". The reconciler calls it at most once a pass, when
	// a container whose unit is not found has no reason kept: so once after
	// each reload, its answer serving every such container, and again only
	// once it failed, or a reload by someone else took a unit away.
	Refusals(ctx context.Context) (Refusals, error)
	// Devices reads the devices of this node's host: none where containers
	// can't be given them.
	Devices(ctx context.Context) ([]devices.Device, error)
	// SyncSecrets makes the engine's secrets those of wanted: by the name
	// the engine keeps each under (PodmanSecretName), the secret it is for.
	// It makes each that is missing, which asks this node's daemon for the
	// secret's value at each start of a container that names it, and
	// removes each of Homestead's that wanted lacks, leaving any other. The
	// engine is given no value.
	SyncSecrets(ctx context.Context, wanted map[string]string) error
}

// RemoveAll stops and deletes every container whose file Homestead wrote
// on this node, and the engine's secrets, then reloads the engine: what a
// node does as it leaves its cluster (spec §6.4, "Leaving"). It removes the
// containers all at once, since each removal waits for its unit to stop: a
// bound on ctx then bounds the slowest stop, not the sum of them. It goes on
// past a container, or the secrets, it cannot remove, and returns every
// error, joined.
func RemoveAll(ctx context.Context, e Engine) error {
	names, err := e.Installed(ctx)
	if err != nil {
		return fmt.Errorf("workload: remove every container: list them: %w", err)
	}
	errs := make([]error, len(names)) // by name; nil for one removed
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			if err := e.Remove(ctx, name); err != nil {
				errs[i] = fmt.Errorf("workload: remove container %s: %w", name, err)
			}
		})
	}
	wg.Wait()
	if err := e.SyncSecrets(ctx, nil); err != nil {
		errs = append(errs, fmt.Errorf("workload: remove every container: remove their secrets: %w", err))
	}
	if err := e.Reload(ctx); err != nil {
		errs = append(errs, fmt.Errorf("workload: remove every container: reload the engine: %w", err))
	}
	return errors.Join(errs...)
}
