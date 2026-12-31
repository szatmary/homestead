package records

import (
	"errors"
	"fmt"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/store"
)

// maxUpdateRecordBytes is the most bytes the update record's value may hold:
// for each node, its ID, a few words, and the names of the containers that ran
// on it, at most 63 bytes each.
const maxUpdateRecordBytes = 256 << 10

// updateKey is where the one update record is stored.
var updateKey = store.Key{Kind: store.KindUpdate, ID: "cluster"}

// Update returns the cluster's update, the last that was started; ok is false
// if none was. A record that Check refuses is an error naming it.
func Update(s *store.Store) (rec *pb.UpdateRecord, ok bool, err error) {
	return checkedGet(s, updateKey, checkedUpdate)
}

// RecordOfUpdate returns rec as a record ready to write.
func RecordOfUpdate(rec *pb.UpdateRecord) (store.Record, error) {
	value, err := proto.Marshal(rec)
	if err != nil {
		return store.Record{}, fmt.Errorf("encode the update record: %w", err)
	}
	return store.Record{Key: updateKey, Value: value}, nil
}

// checkedUpdate decodes r, a live update record, and returns it if it passes
// Check.
func checkedUpdate(r store.Record) (*pb.UpdateRecord, error) {
	if err := checkEncodedSize(r, maxUpdateRecordBytes); err != nil {
		return nil, err
	}
	if r.Key != updateKey {
		return nil, fmt.Errorf("records: an update record is stored under %q, not %q", r.Key.ID, updateKey.ID)
	}
	rec := &pb.UpdateRecord{}
	if err := proto.Unmarshal(r.Value, rec); err != nil {
		return nil, fmt.Errorf("decode update record %q: %w", r.Key.ID, err)
	}
	if err := checkUpdate(rec); err != nil {
		return nil, fmt.Errorf("records: update record %q: %w", r.Key.ID, err)
	}
	return rec, nil
}

// checkUpdate applies Check's rules of the update record to rec: it names a
// release, a state and when it was started; and it holds each node once, by a
// canonical UUID, with a state, of which at most one is under way, with the
// time its turn came.
func checkUpdate(rec *pb.UpdateRecord) error {
	if err := release.CheckVersion(rec.GetVersion()); err != nil {
		return err
	}
	if s := rec.GetState(); s == pb.UpdateState_UPDATE_STATE_UNSPECIFIED || pb.UpdateState_name[int32(s)] == "" {
		return fmt.Errorf("its state is %v", s)
	}
	if err := checkTime("start time", rec.GetStarted()); err != nil {
		return err
	}
	listed, underWay := map[string]bool{}, false
	for _, n := range rec.GetNodes() {
		if id, err := uuid.Parse(n.GetId()); err != nil || id.String() != n.GetId() {
			return fmt.Errorf("the node %q is no canonical UUID", n.GetId())
		}
		if listed[n.GetId()] {
			return fmt.Errorf("the node %s is there twice", n.GetId())
		}
		listed[n.GetId()] = true
		if s := n.GetState(); s == pb.NodeUpdateState_NODE_UPDATE_STATE_UNSPECIFIED || pb.NodeUpdateState_name[int32(s)] == "" {
			return fmt.Errorf("the state of node %s is %v", n.GetId(), s)
		}
		if !UpdateUnderWay(n) {
			continue
		}
		if underWay {
			return errors.New("it updates two nodes at once")
		}
		underWay = true
		if err := checkTime("the start time of node "+n.GetId(), n.GetStarted()); err != nil {
			return err
		}
	}
	return nil
}

// UpdateUnderWay reports whether n is being updated: its turn came, and it is
// neither back nor failed.
func UpdateUnderWay(n *pb.NodeUpdate) bool {
	return n.GetState() == pb.NodeUpdateState_NODE_UPDATE_STATE_DOWNLOADING || n.GetState() == pb.NodeUpdateState_NODE_UPDATE_STATE_INSTALLING
}
