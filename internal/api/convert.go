package api

import (
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/nodeinfo"
)

// checksOf returns checks, a node's Doctor checks, as the API reports them.
func checksOf(checks []doctor.Check) []*pb.DoctorCheck {
	var out []*pb.DoctorCheck
	for _, c := range checks {
		out = append(out, &pb.DoctorCheck{Name: c.Name, Ok: c.OK, Found: c.Found, Fix: c.Fix, Note: c.Note, Containers: c.Containers, Contained: c.Contained})
	}
	return out
}

// factsOf returns f, a node record's facts, as the API reports them.
func factsOf(f *pb.Facts) *pb.NodeFacts {
	out := &pb.NodeFacts{
		Os:            f.GetOs(),
		OsVersion:     f.GetOsVersion(),
		CpuModel:      f.GetCpuModel(),
		Cores:         f.GetCores(),
		Arch:          f.GetArch(),
		MemTotalBytes: f.GetMemBytes(),
		GpuModel:      f.GetGpuModel(),
		Battery:       f.GetBattery(),
		Wired:         f.GetWired(),
	}
	for _, d := range f.GetDisks() {
		out.Disks = append(out.Disks, &pb.NodeDisk{Mount: d.GetMount(), TotalBytes: d.GetTotalBytes()})
	}
	return out
}

// sampleOf returns s, a node's latest usage sample, whole, as the API reports
// it. A reading that the sample lacks is absent, never zero.
func sampleOf(s nodeinfo.Sample) *pb.NodeUsage {
	out := usageOf(s.Usage)
	out.MemCacheBytes = s.MemCache
	out.MemZfsCacheBytes = s.MemZFSCache
	out.CpuCelsius = s.Sensors.CPUCelsius
	out.GpuCelsius = s.Sensors.GPUCelsius
	out.FanRpm = s.Sensors.FanRPM
	out.ZfsPoolsUnavailable = s.PoolsUnavailable
	for _, d := range s.Sensors.Drives {
		out.Drives = append(out.Drives, &pb.DriveTemperature{Name: d.Name, Celsius: d.Celsius})
	}
	for _, p := range s.Pools {
		out.ZfsPools = append(out.ZfsPools, &pb.ZfsPool{Name: p.Name, SizeBytes: p.Size, AllocatedBytes: p.Allocated, Health: p.Health})
	}
	for _, d := range out.Disks {
		details := s.DiskDetails[d.GetMount()]
		d.ZfsPool = details.Pool
		if m := d.GetMeasured(); m != nil {
			m.FreeBytes = details.Free
		}
	}
	return out
}

// usageOf returns u, a usage sample as the history keeps it, as the API
// reports it.
func usageOf(u nodeinfo.Usage) *pb.NodeUsage {
	out := &pb.NodeUsage{
		At:           timestamppb.New(u.At),
		CpuPercent:   u.CPUPercent,
		MemUsedBytes: u.MemUsed,
		Gpu:          gpuOf(u.GPU),
	}
	for _, d := range u.Disks {
		out.Disks = append(out.Disks, diskOf(d))
	}
	return out
}

// diskOf returns d, a sample's reading of one disk, as the API reports it:
// a disk with no reading is unavailable, a value of its own, never a reading
// of zero.
func diskOf(d nodeinfo.DiskUsage) *pb.NodeDiskUsage {
	if !d.Available {
		return &pb.NodeDiskUsage{Mount: d.Mount, Reading: &pb.NodeDiskUsage_Unavailable{Unavailable: &emptypb.Empty{}}}
	}
	measured := &pb.DiskMeasurement{UsedBytes: d.Used, TotalBytes: d.Total}
	return &pb.NodeDiskUsage{Mount: d.Mount, Reading: &pb.NodeDiskUsage_Measured{Measured: measured}}
}

// gpuOf returns g, a sample's GPU reading, as the API reports it: a sample
// with no reading has its GPU unavailable, a value of its own, never a
// reading of zero.
func gpuOf(g nodeinfo.GPUUsage) *pb.GpuUsage {
	if !g.Available {
		return &pb.GpuUsage{Reading: &pb.GpuUsage_Unavailable{Unavailable: &emptypb.Empty{}}}
	}
	return &pb.GpuUsage{Reading: &pb.GpuUsage_Measured{Measured: &pb.GpuMeasurement{Percent: g.Percent, MemUsedBytes: g.MemUsed}}}
}
