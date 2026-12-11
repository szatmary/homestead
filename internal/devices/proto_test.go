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
	for name, r := range map[string]*pb.DeviceRecord{
		`a serial with "`:       {Name: "sdr", NodeId: nodeA.String(), Vendor: "0bda", Product: "2838", Serial: `0001"`},
		"a name that isn't one": {Name: "Bad Name", NodeId: nodeA.String(), Path: "pci0000:00/0000:00:02.0"},
		"a node that isn't one": {Name: "gpu", NodeId: "node-a", Path: "pci0000:00/0000:00:02.0"},
		"a node not canonical":  {Name: "gpu", NodeId: "{" + nodeA.String() + "}", Path: "pci0000:00/0000:00:02.0"},
		"the nil node":          {Name: "gpu", NodeId: "00000000-0000-0000-0000-000000000000", Path: "pci0000:00/0000:00:02.0"},
		"no identity":           {Name: "gpu", NodeId: nodeA.String()},
		"a path out of sysfs":   {Name: "gpu", NodeId: nodeA.String(), Path: "../../etc"},
	} {
		if s, err := ShareFromProto(r); err == nil {
			t.Errorf("ShareFromProto took %s: %+v", name, s)
		}
	}
}
