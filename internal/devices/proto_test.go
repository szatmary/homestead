package devices

import (
	"reflect"
	"testing"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

func TestDeviceProtoRoundTrip(t *testing.T) {
	names := map[Kind]string{
		KindUSB: "DEVICE_KIND_USB", KindSerial: "DEVICE_KIND_SERIAL", KindGPIO: "DEVICE_KIND_GPIO", KindI2C: "DEVICE_KIND_I2C",
		KindSPI: "DEVICE_KIND_SPI", KindVideo: "DEVICE_KIND_VIDEO", KindSound: "DEVICE_KIND_SOUND", KindGPU: "DEVICE_KIND_GPU",
		KindAccelerator: "DEVICE_KIND_ACCELERATOR", KindTVTuner: "DEVICE_KIND_TV_TUNER", KindOptical: "DEVICE_KIND_OPTICAL",
		KindKVM: "DEVICE_KIND_KVM", KindDMAHeap: "DEVICE_KIND_DMA_HEAP", KindOther: "DEVICE_KIND_OTHER",
	}
	if len(names) != len(pb.DeviceKind_name)-1 {
		t.Errorf("the test names %d kinds, and DeviceKind has %d besides UNSPECIFIED", len(names), len(pb.DeviceKind_name)-1)
	}
	for k, name := range names {
		d := Device{Kind: k}
		p := DeviceToProto(d)
		if p.GetKind().String() != name {
			t.Errorf("kind %d is %v, want %s", k, p.GetKind(), name)
		}
		if got, err := DeviceFromProto(p); err != nil || !reflect.DeepEqual(got, d) {
			t.Errorf("kind %d came back as %+v, %v", k, got, err)
		}
	}
	for _, d := range []Device{sdr, amdGPU, {
		Kind: KindGPU, Name: "NVIDIA GPU", Path: "pci0000:00/0000:00:01.0/0000:01:00.0", Vendor: "10de", Product: "2e12", Driver: "nvidia",
		CDI: "nvidia.com/gpu=GPU-0a1b2c3d-4e5f-6a7b-8c9d-0e1f2a3b4c5d", Refused: "no render node",
	}} {
		if got, err := DeviceFromProto(DeviceToProto(d)); err != nil || !reflect.DeepEqual(got, d) {
			t.Errorf("%+v came back as %+v, %v", d, got, err)
		}
	}
	for _, k := range []pb.DeviceKind{pb.DeviceKind_DEVICE_KIND_UNSPECIFIED, 99} {
		if _, err := DeviceFromProto(&pb.Device{Kind: k}); err == nil {
			t.Errorf("DeviceFromProto took the kind %v", k)
		}
	}
}

// A share read from its record is checked: one that fails isn't returned.
func TestShareFromProtoChecks(t *testing.T) {
	for _, s := range []Share{
		{Name: "sdr", Node: nodeA, Vendor: "0bda", Product: "2838", Serial: "00000001"},
		{Name: "gpu", Node: nodeB, Path: "pci0000:00/0000:00:02.0", Many: true},
	} {
		if got, err := ShareFromProto(ShareToProto(s)); err != nil || got != s {
			t.Errorf("%+v came back as %+v, %v", s, got, err)
		}
	}
	for _, tc := range []struct {
		name   string
		record *pb.DeviceRecord
		want   string
	}{
		{`a serial with "`, &pb.DeviceRecord{Name: "sdr", NodeId: nodeA.String(), Vendor: "0bda", Product: "2838", Serial: `0001"`}, "sdr: a bad serial number"},
		{"a name that isn't one", &pb.DeviceRecord{Name: "Bad Name", NodeId: nodeA.String(), Path: "pci0000:00/0000:00:02.0"}, "a bad name"},
		{"a bad name and node", &pb.DeviceRecord{Name: "Bad Name", NodeId: "node-a", Path: "pci0000:00/0000:00:02.0"}, "a bad name"},
		{"a node that isn't one", &pb.DeviceRecord{Name: "gpu", NodeId: "node-a", Path: "pci0000:00/0000:00:02.0"}, "gpu: a bad node ID"},
		{"a node not canonical", &pb.DeviceRecord{Name: "gpu", NodeId: "{" + nodeA.String() + "}", Path: "pci0000:00/0000:00:02.0"}, "gpu: a bad node ID"},
		{"the nil node", &pb.DeviceRecord{Name: "gpu", NodeId: "00000000-0000-0000-0000-000000000000", Path: "pci0000:00/0000:00:02.0"}, "gpu: no node"},
		{"no identity", &pb.DeviceRecord{Name: "gpu", NodeId: nodeA.String()}, "gpu: no identity"},
		{"a path out of sysfs", &pb.DeviceRecord{Name: "gpu", NodeId: nodeA.String(), Path: "../../etc"}, "gpu: a bad path"},
	} {
		if s, err := ShareFromProto(tc.record); err == nil || err.Error() != tc.want {
			t.Errorf("for %s, ShareFromProto = %+v, %v; want %q", tc.name, s, err, tc.want)
		}
	}
}
