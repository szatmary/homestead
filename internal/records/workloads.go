package records

import (
	"fmt"

	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/store"
)

// WorkloadKindContainer is the kind of a workload that is a Podman
// container, defined by a quadlet .container file.
const WorkloadKindContainer = "container"

// maxWorkloadRecordBytes is the most bytes a workload record's value may
// hold: the largest file, and room for the record's other fields.
const maxWorkloadRecordBytes = quadlet.MaxFileBytes + 1024

// Workload is a live workload record, with the name it is stored under and
// the stamp of its version.
type Workload struct {
	Name  string
	Rec   *pb.WorkloadRecord
	Stamp hlc.Stamp
}

// Workloads returns every live workload record, sorted by name (the store
// lists a kind in key order). A record that Check refuses is an error naming
// it.
func Workloads(s *store.Store) ([]Workload, error) {
	return checkedList(s, store.KindWorkload, CheckedWorkload)
}

// WorkloadNamed returns the live workload record stored under name; ok is
// false if there is none. A record that Check refuses is an error naming it.
func WorkloadNamed(s *store.Store, name string) (Workload, bool, error) {
	return checkedGet(s, store.Key{Kind: store.KindWorkload, ID: name}, CheckedWorkload)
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
	if err := checkWorkload(r.Key.ID, w); err != nil {
		return Workload{}, fmt.Errorf("records: workload record %q: %w", r.Key.ID, err)
	}
	return Workload{Name: r.Key.ID, Rec: w, Stamp: r.Stamp}, nil
}

// checkWorkload applies Check's rules of workload records to w, stored under
// name.
func checkWorkload(name string, w *pb.WorkloadRecord) error {
	if err := quadlet.CheckName(name); err != nil {
		return err
	}
	if w.GetKind() != WorkloadKindContainer {
		return fmt.Errorf("its kind %q is not %q", w.GetKind(), WorkloadKindContainer)
	}
	want, err := workloadPlacement(name, w.GetFile())
	if err != nil {
		return fmt.Errorf("its file: %w", err)
	}
	if w.GetPlacement() != want {
		return fmt.Errorf("its placement is %s, but its file's is %s", w.GetPlacement(), want)
	}
	return nil
}

// workloadPlacement checks file as the definition of container name and
// returns the record placement of its [Homestead] section. Its error is
// quadlet.Check's, as it is.
func workloadPlacement(name string, file []byte) (pb.WorkloadPlacement, error) {
	placement, err := quadlet.Check(name, file)
	if err != nil {
		return 0, err
	}
	return WorkloadPlacement(placement)
}

// WorkloadPlacement returns p, the placement a file's [Homestead] section
// names, as the record's. A placement with no record placement is an
// error.
func WorkloadPlacement(p quadlet.Placement) (pb.WorkloadPlacement, error) {
	switch p {
	case quadlet.PlacementEveryNode:
		return pb.WorkloadPlacement_WORKLOAD_PLACEMENT_EVERY_NODE, nil
	}
	return 0, fmt.Errorf("the file's placement %d has no record placement", p)
}

// WorkloadValue returns the value of the workload record of the container
// called name whose definition is file, once the file passes
// quadlet.Check: the error is that of quadlet.Check, Problems or
// CheckName's, found with errors.As.
func WorkloadValue(name string, file []byte) ([]byte, error) {
	placement, err := workloadPlacement(name, file)
	if err != nil {
		return nil, err
	}
	return proto.Marshal(&pb.WorkloadRecord{Kind: WorkloadKindContainer, File: file, Placement: placement})
}
