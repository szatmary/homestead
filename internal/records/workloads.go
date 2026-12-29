package records

import (
	"cmp"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/store"
)

// WorkloadKindContainer is the kind of a workload that is a Podman
// container, defined by a quadlet .container file.
const WorkloadKindContainer = "container"

// maxWorkloadRecordBytes is the most bytes a workload record's value may
// hold: the largest file, and room for the record's other fields.
const maxWorkloadRecordBytes = quadlet.MaxFileBytes + 1024

// Workload is a live workload record, with the name it is stored under, the
// stamp of its version, and what it says that the proto does not hold
// parsed: its image, placement, folders, devices and secrets, from the file,
// and when it was created.
type Workload struct {
	Name      string
	Rec       *pb.WorkloadRecord
	Stamp     hlc.Stamp
	Image     string // Image= of its file
	Placement quadlet.Placement
	Ports     []quadlet.HostPort      // the host ports its file takes
	Local     []string                // the paths in the container of its Local folders, in file order
	Network   []quadlet.NetworkFolder // its Network folders, in file order
	Cluster   []string                // the paths in the container of its Cluster folders, in file order
	Devices   []string                // the shares its file names in Device=
	Web       []quadlet.WebTarget     // where its node looks for web pages
	Secrets   []quadlet.SecretUse     // the secrets its file names in Secret=, in file order
	Created   time.Time
	Restarted hlc.Stamp // when Restart was last called; zero if it never was
	NetworkOf string    // the container whose network its file has it use, or ""
}

// Workloads returns every live workload record, sorted by name (the store
// lists a kind in key order). A record that Check refuses is an error naming
// it.
func Workloads(s *store.Store) ([]Workload, error) {
	return checkedList(s, store.KindWorkload, CheckedWorkload)
}

// WorkloadKey is the store key of the workload called name.
func WorkloadKey(name string) store.Key { return store.Key{Kind: store.KindWorkload, ID: name} }

// WorkloadNamed returns the live workload record stored under name; ok is
// false if there is none. A record that Check refuses is an error naming it.
func WorkloadNamed(s *store.Store, name string) (Workload, bool, error) {
	return checkedGet(s, WorkloadKey(name), CheckedWorkload)
}

// CheckedWorkload decodes r, a live workload record, and returns it if it
// passes Check.
func CheckedWorkload(r store.Record) (Workload, error) {
	if err := checkEncodedSize(r, maxWorkloadRecordBytes); err != nil {
		return Workload{}, err
	}
	w := &pb.WorkloadRecord{}
	if err := proto.Unmarshal(r.Value, w); err != nil {
		return Workload{}, fmt.Errorf("decode workload record %q: %w", r.Key.ID, err)
	}
	def, err := checkWorkload(r.Key.ID, w)
	if err != nil {
		return Workload{}, fmt.Errorf("records: workload record %q: %w", r.Key.ID, err)
	}
	var restarted hlc.Stamp
	if w.GetRestarted() != nil {
		if restarted, err = DecodeStamp(w.GetRestarted()); err != nil {
			return Workload{}, fmt.Errorf("records: workload record %q: its last restart: %w", r.Key.ID, err)
		}
	}
	return Workload{Name: r.Key.ID, Rec: w, Stamp: r.Stamp, Image: def.Image, Placement: def.Placement, Ports: def.Ports, Local: def.Local, Network: def.Network, Cluster: def.Cluster, Devices: def.Devices, Web: def.Web, Secrets: def.Secrets, Created: w.GetCreated().AsTime(), Restarted: restarted, NetworkOf: def.NetworkOf}, nil
}

// Version is the version of w's definition, as the API gives it: Stop, Start
// and Restart write the record, and leave it as it was.
func (w Workload) Version() string { return cmp.Or(w.Rec.GetVersion(), Version(w.Stamp)) }

// RunImage is the image w's nodes run: the file's Image=, at the digest an
// update pinned it to while the pin counts (pin).
func (w Workload) RunImage() string {
	if p := w.pin(); p != nil {
		return w.atDigest(p.GetDigest())
	}
	return w.Image
}

// PreviousImage is the image that w ran before its last update, which it can
// go back to; "" if there is none, or the pin doesn't count (pin).
func (w Workload) PreviousImage() string {
	if previous := w.pin().GetPrevious(); previous != "" {
		return w.atDigest(previous)
	}
	return ""
}

// pin is w's pin while it counts: as long as the file's Image= is what it
// was when the pin was made. nil otherwise.
func (w Workload) pin() *pb.ImagePin {
	if p := w.Rec.GetPin(); p.GetImage() == w.Image {
		return p
	}
	return nil
}

// atDigest is the file's image at digest, one of its pin's, which checkPin
// passed: one that didn't is a bug, and atDigest panics.
func (w Workload) atDigest(digest string) string {
	image, err := registry.WithDigest(w.Image, digest)
	if err != nil {
		panic(fmt.Errorf("records: workload %s: its pin was not checked: %w", w.Name, err))
	}
	return image
}

// WithFile returns the value of w's record with file as its definition, once
// file passes quadlet.Check, as WorkloadValue does for a new container. A
// file of another image drops the pin.
func (w Workload) WithFile(file []byte) ([]byte, error) {
	def, err := quadlet.Check(w.Name, file)
	if err != nil {
		return nil, err
	}
	rec := proto.CloneOf(w.Rec)
	rec.File, rec.Version = file, ""
	if rec.GetPin().GetImage() != def.Image {
		rec.Pin = nil
	}
	return proto.Marshal(rec)
}

// WithRun returns the value of w's record with change made to it, which
// leaves the definition as it is, and so its version; nil if change changes
// nothing. Its error is change's.
func (w Workload) WithRun(change func(*pb.WorkloadRecord) error) ([]byte, error) {
	rec := proto.CloneOf(w.Rec)
	if err := change(rec); err != nil || proto.Equal(rec, w.Rec) {
		return nil, err
	}
	rec.Version = w.Version()
	return proto.Marshal(rec)
}

// checkWorkload applies Check's rules of workload records to w, stored under
// name, and returns what its file says.
func checkWorkload(name string, w *pb.WorkloadRecord) (quadlet.Definition, error) {
	if err := quadlet.CheckWorkloadName(name); err != nil {
		return quadlet.Definition{}, err
	}
	if w.GetKind() != WorkloadKindContainer {
		return quadlet.Definition{}, fmt.Errorf("its kind %q is not %q", w.GetKind(), WorkloadKindContainer)
	}
	if w.GetCreated() == nil {
		return quadlet.Definition{}, errors.New("it has no created time")
	}
	if err := checkPin(w.GetPin()); err != nil {
		return quadlet.Definition{}, fmt.Errorf("its pin: %w", err)
	}
	def, err := quadlet.Check(name, w.GetFile())
	if err != nil {
		return quadlet.Definition{}, fmt.Errorf("its file: %w", err)
	}
	return def, nil
}

// checkPin returns an error unless p, if there is one, holds an image at a
// digest, and at the previous one if it names one.
func checkPin(p *pb.ImagePin) error {
	if p == nil {
		return nil
	}
	if _, err := registry.WithDigest(p.GetImage(), p.GetDigest()); err != nil {
		return err
	}
	if p.GetPrevious() == "" {
		return nil
	}
	if _, err := registry.WithDigest(p.GetImage(), p.GetPrevious()); err != nil {
		return fmt.Errorf("the previous image: %w", err)
	}
	return nil
}

// WorkloadValue returns the value of the workload record of the container
// called name, created at created, whose definition is file, once the file
// passes quadlet.Check: the error is that of quadlet.Check, Problems or
// CheckWorkloadName's, found with errors.As.
func WorkloadValue(name string, file []byte, created time.Time) ([]byte, error) {
	if _, err := quadlet.Check(name, file); err != nil {
		return nil, err
	}
	return proto.Marshal(&pb.WorkloadRecord{Kind: WorkloadKindContainer, File: file, Created: timestamppb.New(created)})
}
