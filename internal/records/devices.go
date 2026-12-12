package records

import (
	"fmt"

	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/store"
)

// maxDeviceRecordBytes is the most bytes a device record's value may hold:
// room for the longest path a share may give, and its other fields.
const maxDeviceRecordBytes = 8 << 10

// Devices returns every live share, sorted by name (the store lists a kind
// in key order). A record that Check refuses is an error naming it.
func Devices(s *store.Store) ([]devices.Share, error) {
	return checkedList(s, store.KindDevice, CheckedDevice)
}

// CheckedDevice decodes r, a live device record, and returns its share if it
// passes Check: a share that devices.Share.Check passes, stored under its
// own name.
func CheckedDevice(r store.Record) (devices.Share, error) {
	if err := checkEncodedSize(r, maxDeviceRecordBytes); err != nil {
		return devices.Share{}, err
	}
	rec := &pb.DeviceRecord{}
	if err := proto.Unmarshal(r.Value, rec); err != nil {
		return devices.Share{}, fmt.Errorf("decode device record %q: %w", r.Key.ID, err)
	}
	s, err := devices.ShareFromProto(rec)
	if err == nil && s.Name != r.Key.ID {
		err = fmt.Errorf("its name %q is not its key", s.Name)
	}
	if err != nil {
		return devices.Share{}, fmt.Errorf("records: device record %q: %w", r.Key.ID, err)
	}
	return s, nil
}

// DeviceValue returns the value of the device record of s, once it passes
// Check: the error is Check's, naming the record.
func DeviceValue(s devices.Share) ([]byte, error) {
	value, err := proto.Marshal(devices.ShareToProto(s))
	if err != nil {
		return nil, fmt.Errorf("encode device record %q: %w", s.Name, err)
	}
	if _, err := CheckedDevice(store.Record{Key: store.Key{Kind: store.KindDevice, ID: s.Name}, Value: value}); err != nil {
		return nil, err
	}
	return value, nil
}
