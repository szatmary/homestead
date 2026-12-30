package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/membership"
)

// shareFoldersOf returns the Network folders check among checks, and whether
// there is one.
func shareFoldersOf(checks []doctor.Check) (doctor.Check, bool) {
	i := slices.IndexFunc(checks, func(c doctor.Check) bool { return c.Name == doctor.ShareFoldersCheck })
	if i < 0 {
		return doctor.Check{}, false
	}
	return checks[i], true
}

// A writable share is saved on a folder Homestead can only read. Its node
// then reports the share's problem, "needs sudo homestead fix on" it,
// and the Doctor's Network folders check fails, with that command, holding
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
	checkFolders(t, core)

	report := core.SelfReport()
	if want := []membership.ShareProblem{{Share: mediaID, Problem: "needs sudo homestead fix on first"}}; !slices.Equal(report.Shares, want) {
		t.Errorf("the report's shares = %+v, want %+v", report.Shares, want)
	}
	want := doctor.Check{Name: doctor.ShareFoldersCheck, Found: "Homestead can't write " + locked, Fix: doctor.FixCommand, Contained: true}
	if got, ok := shareFoldersOf(report.Checks); !ok || !got.Equal(want) {
		t.Errorf("the Network folders check = %+v, %v; want %+v", got, ok, want)
	}
	if b, blocked := doctor.Blocking(report.Checks); blocked {
		t.Errorf("Blocking = %+v; want the node to run its other containers", b)
	}

	if err := os.Chmod(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	checkFolders(t, core)
	report = core.SelfReport()
	if len(report.Shares) != 0 {
		t.Errorf("the report's shares once Homestead can write there = %+v, want none", report.Shares)
	}
	want = doctor.Check{Name: doctor.ShareFoldersCheck, OK: true, Found: "1 folder", Contained: true}
	if got, ok := shareFoldersOf(report.Checks); !ok || !got.Equal(want) {
		t.Errorf("the Network folders check once Homestead can write there = %+v, %v; want %+v", got, ok, want)
	}
}

// homestead fix opens up the folders of the writable shares on this node
// alone, each once, checked at the call: not a read-only share's, nor one
// on another node. The check is taken in as the latest. A node with no
// share shows no Network folders check.
func TestShareFoldersListsWritableSharesHere(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads and writes any folder: the test needs an account a folder shuts out")
	}
	fake := clock.NewFake(start)
	core, _ := folderCore(t, fake)
	if _, shown := shareFoldersOf(core.SelfReport().Checks); shown {
		t.Error("a node with no share shows a Network folders check")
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
	got, err := core.shareFolders.writable()
	want := []*pb.LocalShareFolder{
		{Path: open},
		{Path: locked, Problem: pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_WRITE},
	}
	if err != nil || !slices.EqualFunc(got, want, func(a, b *pb.LocalShareFolder) bool { return proto.Equal(a, b) }) {
		t.Errorf("writable() = %v, %v; want %v", got, err, want)
	}
	if check, ok := shareFoldersOf(core.SelfReport().Checks); !ok || check.OK {
		t.Errorf("the Network folders check after writable() = %+v, %v; want it failed, as the check found", check, ok)
	}
}

// checkFolders has core check the folder of each share on it, as a
// heartbeat does, and waits for the verdicts.
func checkFolders(t *testing.T, core *Core) {
	t.Helper()
	s := core.shareFolders
	s.checkAll()
	settles(t, "the folders' checks end", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, f := range s.folders {
			if f.running {
				return false
			}
		}
		return true
	})
}

// settles fails the test unless cond holds within a few seconds of real
// time, as goroutines that a fake clock woke catch up.
func settles(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 5s", what)
		}
	}
}

// A share's folder that hangs, as on a network filesystem whose server is
// away, holds up only its own checks. The other share's folder is still
// checked once a heartbeat; the hung folder's share shows that it doesn't
// answer once its check runs over folderCheckLimit; and the fix's call
// fails after folderCheckLimit, naming it. However many heartbeats and
// calls ask, one check of it runs at most, and once it answers, its
// verdict is taken in.
func TestAHungFolderHoldsUpOnlyItself(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := folderCore(t, fake)
	writeShare(t, core, mediaID, "Media", core.ID(), "/srv/media")
	writeShare(t, core, filmsID, "Films", core.ID(), "/srv/films")
	const cantRead = "Homestead can't read there"
	var (
		mu            sync.Mutex
		films         = errors.New(cantRead)
		hanging, most int // checks of /srv/media running, and the most at once
	)
	hung := make(chan struct{})
	answer := sync.OnceFunc(func() { close(hung) })
	core.shareFolders.access = func(_, dir string, _ []string, _ bool) error {
		mu.Lock()
		if dir == "/srv/films" {
			defer mu.Unlock()
			return films
		}
		hanging++
		most = max(most, hanging)
		mu.Unlock()
		<-hung
		mu.Lock()
		hanging--
		mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	var running sync.WaitGroup
	running.Go(func() { core.shareFolders.run(ctx) })
	t.Cleanup(func() { answer(); cancel(); running.Wait() })
	problem := func(share string) string {
		for _, p := range core.SelfReport().Shares {
			if p.Share == share {
				return p.Problem
			}
		}
		return ""
	}

	settles(t, "the films share's problem shows", func() bool { return problem(filmsID) == cantRead })
	mu.Lock()
	films = nil
	mu.Unlock()
	fake.Advance(membership.Interval)
	settles(t, "the films share's problem clears a heartbeat later", func() bool { return problem(filmsID) == "" })
	fake.Advance(folderCheckLimit)
	settles(t, "the media share shows its folder doesn't answer", func() bool { return problem(mediaID) == errHangs.Error() })

	for range 2 {
		done := make(chan error, 1)
		go func() {
			_, err := core.shareFolders.writable()
			done <- err
		}()
		var err error
		settles(t, "the fix's call returns", func() bool {
			fake.Advance(folderCheckLimit)
			select {
			case err = <-done:
				return true
			default:
				return false
			}
		})
		if !errors.Is(err, errHangs) || !strings.Contains(err.Error(), "/srv/media") {
			t.Errorf("writable() with a folder that hangs = %v, want %v, naming it", err, errHangs)
		}
	}

	answer()
	settles(t, "the media folder's verdict is taken in once it answers", func() bool { return problem(mediaID) == "" })
	mu.Lock()
	defer mu.Unlock()
	if most != 1 {
		t.Errorf("checks of the hung folder at once = %d, want 1", most)
	}
}

// statusClient is a storage-client whose Status answers with mounts.
type statusClient struct {
	pbconnect.UnimplementedStorageClientServiceHandler

	mu     sync.Mutex
	mounts []*pb.StorageMountStatus
}

func (s *statusClient) Status(context.Context, *pb.StorageClientServiceStatusRequest) (*pb.StorageClientServiceStatusResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &pb.StorageClientServiceStatusResponse{Mounts: s.mounts}, nil
}

func (s *statusClient) set(mounts ...*pb.StorageMountStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mounts = mounts
}

// Once a share's folder on its own node can be written in, the share's
// problem is gone from the node's report within one heartbeat: its folder
// is checked, and the storage-client, whose containers wait on the share,
// asked how it stands, once a heartbeat each, not at the next pass.
func TestShareProblemClearsWithinAHeartbeat(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads and writes any folder: the test needs an account a folder shuts out")
	}
	fake := clock.NewFake(start)
	core, dir := folderCore(t, fake)
	locked := filepath.Join(t.TempDir(), "media")
	if err := os.Mkdir(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })
	writeShare(t, core, mediaID, "Media", core.ID(), locked)
	const needsFix = "needs sudo homestead fix on first"
	client := &statusClient{}
	client.set(&pb.StorageMountStatus{
		Container: "web", State: pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, Detail: needsFix,
		Shares: []*pb.StorageShareProblem{{ShareId: mediaID, Problem: needsFix}},
	})
	serveStorageClient(t, dir, client)

	ctx, cancel := context.WithCancel(t.Context())
	var running sync.WaitGroup
	running.Go(func() { core.shareFolders.run(ctx) })
	running.Go(func() { core.folders.watchShares(ctx) })
	t.Cleanup(func() { cancel(); running.Wait() })
	want := []membership.ShareProblem{{Share: mediaID, Problem: needsFix}}
	// The folder's check and the storage-client's answer each show it alone.
	settles(t, "the folder's check and the storage-client both report the problem", func() bool {
		return len(core.shareFolders.problems()) == 1 && len(core.folders.shareProblems()) == 1
	})
	if got := core.SelfReport().Shares; !slices.Equal(got, want) {
		t.Fatalf("the node's report of its shares = %v, want %v", got, want)
	}

	if err := os.Chmod(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	client.set(&pb.StorageMountStatus{Container: "web", State: pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING})
	fake.Advance(membership.Interval)
	settles(t, "the share's problem is gone after one heartbeat", func() bool { return len(core.SelfReport().Shares) == 0 })
}
