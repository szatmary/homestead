package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/membership"
)

// shareFoldersOf returns the Share folders check among checks, and whether
// there is one.
func shareFoldersOf(checks []doctor.Check) (doctor.Check, bool) {
	i := slices.IndexFunc(checks, func(c doctor.Check) bool { return c.Name == shareFoldersCheck })
	if i < 0 {
		return doctor.Check{}, false
	}
	return checks[i], true
}

// A writable share is saved on a folder Homestead can only read. Its node
// then reports the share's problem, "needs `sudo homestead fix` on" it,
// and the Doctor's Share folders check fails, with that command, holding
// back no other container. Once Homestead can write there, the next check
// clears both. A read-only share of the folder has no problem.
func TestShareFoldersWaitForTheFix(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads and writes any folder: the test needs an account a folder shuts out")
	}
	core, _ := folderCore(t, clock.NewFake(start))
	locked := filepath.Join(t.TempDir(), "media")
	if err := os.Mkdir(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })
	if err := core.checkShareFolder(t.Context(), core.ID(), locked); err != nil {
		t.Fatalf("checkShareFolder of a folder Homestead can only read = %v; want it taken", err)
	}
	writeShare(t, core, mediaID, "Media", core.ID(), locked)
	putShare(t, core, filmsID, &pb.ShareRecord{Name: "Films", NodeId: core.ID().String(), Path: locked, ReadOnly: true})
	core.shareFolders.check()

	report := core.SelfReport()
	if want := []membership.ShareProblem{{Share: mediaID, Problem: "needs `sudo homestead fix` on first"}}; !slices.Equal(report.Shares, want) {
		t.Errorf("the report's shares = %+v, want %+v", report.Shares, want)
	}
	want := doctor.Check{Name: shareFoldersCheck, Found: "Homestead can't write " + locked, Fix: doctor.FixCommand, Contained: true}
	if got, ok := shareFoldersOf(report.Checks); !ok || !got.Equal(want) {
		t.Errorf("the Share folders check = %+v, %v; want %+v", got, ok, want)
	}
	if b, blocked := doctor.Blocking(report.Checks); blocked {
		t.Errorf("Blocking = %+v; want the node to run its other containers", b)
	}

	if err := os.Chmod(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	core.shareFolders.check()
	report = core.SelfReport()
	if len(report.Shares) != 0 {
		t.Errorf("the report's shares once Homestead can write there = %+v, want none", report.Shares)
	}
	want = doctor.Check{Name: shareFoldersCheck, OK: true, Found: "1 folder", Contained: true}
	if got, ok := shareFoldersOf(report.Checks); !ok || !got.Equal(want) {
		t.Errorf("the Share folders check once Homestead can write there = %+v, %v; want %+v", got, ok, want)
	}
}

// homestead fix opens up the folders of the writable shares on this node
// alone, each once, checked at the call: not a read-only share's, nor one
// on another node. The check is taken in as the latest. A node with no
// share shows no Share folders check.
func TestShareFoldersListsWritableSharesHere(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads and writes any folder: the test needs an account a folder shuts out")
	}
	fake := clock.NewFake(start)
	core, _ := folderCore(t, fake)
	if _, shown := shareFoldersOf(core.SelfReport().Checks); shown {
		t.Error("a node with no share shows a Share folders check")
	}
	worker, _ := newWorker(t, core, fake)
	dir := t.TempDir()
	locked, open, idle := filepath.Join(dir, "media"), filepath.Join(dir, "films"), filepath.Join(dir, "music")
	for path, mode := range map[string]os.FileMode{locked: 0o500, open: 0o700, idle: 0o500} {
		if err := os.Mkdir(path, mode); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(path, 0o700) })
	}
	const (
		showsID = "4c1e8b2a-6d3f-4a5e-9b7c-1d2e3f4a5b6c"
		musicID = "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d"
		awayID  = "1f2e3d4c-5b6a-4978-8d6c-5b4a39281706"
	)
	writeShare(t, core, mediaID, "Media", core.ID(), locked)
	writeShare(t, core, showsID, "Shows", core.ID(), locked)
	writeShare(t, core, filmsID, "Films", core.ID(), open)
	putShare(t, core, musicID, &pb.ShareRecord{Name: "Music", NodeId: core.ID().String(), Path: idle, ReadOnly: true})
	writeShare(t, core, awayID, "Away", worker.ID(), "/srv/away")
	got, listed := core.shareFolders.writable()
	want := []*pb.LocalShareFolder{
		{Path: open},
		{Path: locked, Problem: pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_WRITE},
	}
	if !listed || !slices.EqualFunc(got, want, func(a, b *pb.LocalShareFolder) bool { return proto.Equal(a, b) }) {
		t.Errorf("writable() = %v, %v; want %v, true", got, listed, want)
	}
	if check, ok := shareFoldersOf(core.SelfReport().Checks); !ok || check.OK {
		t.Errorf("the Share folders check after writable() = %+v, %v; want it failed, as the check found", check, ok)
	}
}
