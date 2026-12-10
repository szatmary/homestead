package api

import (
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/nodeinfo"
)

// checksOf returns checks, a node's Doctor checks, as the API reports them:
// each command of a fix as one line, shell-quoted (doctor.CommandLine).
func checksOf(checks []doctor.Check) []*pb.DoctorCheck {
	var out []*pb.DoctorCheck
	for _, c := range checks {
		dc := &pb.DoctorCheck{Name: c.Name, Ok: c.OK, Found: c.Found, Fix: c.Fix, Note: c.Note}
		for _, args := range c.Run {
			dc.Run = append(dc.Run, doctor.CommandLine(args))
		}
		out = append(out, dc)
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

// usageOf returns u, a usage sample, as the API reports it.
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
	return &pb.NodeDiskUsage{Mount: d.Mount, Reading: &pb.NodeDiskUsage_Measured{Measured: &pb.DiskMeasurement{UsedBytes: d.Used, TotalBytes: d.Total}}}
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
