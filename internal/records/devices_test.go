package records

import (
	"testing"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/store/storetest"
)

func deviceRecord(t *testing.T, key string, r *pb.DeviceRecord) store.Record {
	t.Helper()
	return store.Record{Key: store.Key{Kind: store.KindDevice, ID: key}, Value: encode(t, r)}
}

// sdr is a share that follows its device, by its serial number.
var sdr = devices.Share{Name: "sdr", Node: uuid.New(), Vendor: "0bda", Product: "2838", Serial: "00000001"}

// A device record passes Check only under its own name, and only as a share
// that devices' Check passes; DeviceValue writes one that does, and
// CheckedDevice reads it back.
func TestCheckedDevice(t *testing.T) {
	with := func(change func(*pb.DeviceRecord)) *pb.DeviceRecord {
		r := devices.ShareToProto(sdr)
		change(r)
		return r
	}
	byPort := with(func(r *pb.DeviceRecord) { r.Serial, r.Port = "", "1-1.3" })
	byPath := with(func(r *pb.DeviceRecord) {
		r.Vendor, r.Product, r.Serial, r.Path = "", "", "", "pci0000:00/0000:00:02.0"
	})
	badSerial := with(func(r *pb.DeviceRecord) { r.Serial = `0001"` })
	runCheckCases(t, map[string]checkCase{
		"a share that follows its device": {r: deviceRecord(t, "sdr", devices.ShareToProto(sdr))},
		"a share by port":                 {r: deviceRecord(t, "sdr", byPort)},
		"a share by path":                 {r: deviceRecord(t, "sdr", byPath)},
		"a deleted record":                {r: store.Record{Key: store.Key{Kind: store.KindDevice, ID: "sdr"}, Deleted: true}},
		"a key other than its name":       {r: deviceRecord(t, "radio", devices.ShareToProto(sdr)), wantErr: "not its key"},
		"a bad serial":                    {r: deviceRecord(t, "sdr", badSerial), wantErr: "a bad serial number"},
		"a value that won't parse":        {r: store.Record{Key: store.Key{Kind: store.KindDevice, ID: "sdr"}, Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode device record"},
	})

	value, err := DeviceValue(sdr)
	if err != nil {
		t.Fatal(err)
	}
	got, err := CheckedDevice(store.Record{Key: store.Key{Kind: store.KindDevice, ID: "sdr"}, Value: value})
	if err != nil || got != sdr {
		t.Errorf("CheckedDevice of DeviceValue = %+v, %v; want %+v", got, err, sdr)
	}
	bad := sdr
	bad.Serial = "a b"
	if _, err := DeviceValue(bad); err == nil {
		t.Error("DeviceValue accepted a bad serial number")
	}
}

// Devices lists the live shares, sorted by name.
func TestDevicesSortedAndLive(t *testing.T) {
	f := storetest.New(t)
	for _, name := range []string{"zigbee", "gpu", "gone"} {
		s := sdr
		s.Name = name
		f.Put(t, store.Key{Kind: store.KindDevice, ID: name}, devices.ShareToProto(s))
	}
	if _, err := f.Store.Delete(f.Clock, store.Key{Kind: store.KindDevice, ID: "gone"}); err != nil {
		t.Fatal(err)
	}
	got, err := Devices(f.Store)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "gpu" || got[1].Name != "zigbee" {
		t.Fatalf("Devices = %+v, want gpu, zigbee", got)
	}
}
