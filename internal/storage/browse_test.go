package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/hostfolder"
)

const (
	noProblem = pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_UNSPECIFIED
	ownFolder = pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_HOMESTEAD
	cantRead  = pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_READ
)

// browseTree makes a folder holding folders A, b and c, a file, a link to
// b and a link to nothing, and a data directory inside folder outer, and
// returns the folder and the data directory.
func browseTree(t *testing.T) (folder, dataDir string) {
	t.Helper()
	folder = t.TempDir()
	for _, dir := range []string{"A", "b", "c", "outer/homestead"} {
		if err := os.MkdirAll(filepath.Join(folder, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	dataDir = filepath.Join(folder, "outer", "homestead")
	if err := os.WriteFile(filepath.Join(folder, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"toB": filepath.Join(folder, "b"), "gone": filepath.Join(folder, "nothing")} {
		if err := os.Symlink(target, filepath.Join(folder, link)); err != nil {
			t.Fatal(err)
		}
	}
	return folder, dataDir
}

func browse(t *testing.T, dir string, own ...string) *pb.ShareServiceBrowseResponse {
	t.Helper()
	resp, err := browseFolder(t.Context(), dir, own, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("browseFolder(%s) = %v", dir, err)
	}
	return resp
}

// row is a folder as Browse lists it.
type row struct {
	name      string
	problem   pb.ShareFolderProblem
	cantWrite bool
	canOpen   bool
}

func rows(resp *pb.ShareServiceBrowseResponse) []row {
	out := make([]row, len(resp.GetFolders()))
	for i, f := range resp.GetFolders() {
		out[i] = row{f.GetName(), f.GetProblem(), f.GetCantWrite(), f.GetCanOpen()}
	}
	return out
}

// Browse lists the folders in a folder, and the links to folders, sorted
// by name in any case: no file, and no link that leads nowhere. A folder
// that holds the data directory, the folder listed among them, can be gone
// into, though it can't be a share's; the data directory can't.
func TestBrowseListsFoldersOnly(t *testing.T) {
	folder, dataDir := browseTree(t)
	resp := browse(t, folder, dataDir)
	want := []row{{"A", noProblem, false, true}, {"b", noProblem, false, true}, {"c", noProblem, false, true}, {"outer", ownFolder, false, true}, {"toB", noProblem, false, true}}
	if got := rows(resp); !slices.Equal(got, want) || resp.GetUnlisted() != noProblem || resp.GetProblem() != ownFolder || resp.GetMore() {
		t.Errorf("Browse of the folder = %v, %v; want %v", got, resp, want)
	}
	inner := browse(t, filepath.Dir(dataDir), dataDir)
	if got := rows(inner); !slices.Equal(got, []row{{"homestead", ownFolder, false, false}}) || inner.GetProblem() != ownFolder {
		t.Errorf("Browse of the folder that holds the data directory = %v, %v; want it listed, and the data directory not to be gone into", got, inner)
	}
}

// A folder the homestead account can't write in can be gone into, and be a
// share's, which says what a writable share of it needs, in a few words
// that name its node; one it can't read can't be either.
func TestBrowseSaysWhatTheAccountCantDo(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads and writes any folder: the test needs an account a folder shuts out")
	}
	folder := t.TempDir()
	for name, mode := range map[string]os.FileMode{"locked": 0o500, "unlisted": 0o300} {
		if err := os.Mkdir(filepath.Join(folder, name), mode); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(filepath.Join(folder, name), 0o700) })
	}
	want := []row{{"locked", noProblem, true, true}, {"unlisted", cantRead, false, false}}
	if got := rows(browse(t, folder)); !slices.Equal(got, want) {
		t.Errorf("Browse = %v, want %v", got, want)
	}
	if got := browse(t, filepath.Join(folder, "locked")); got.GetProblem() != noProblem || !got.GetCantWrite() || got.GetUnlisted() != noProblem {
		t.Errorf("Browse of the folder the account can't write in = %v, want it listed, not writable", got)
	}
	if got := browse(t, folder); got.GetCantWrite() {
		t.Errorf("Browse of a folder the account can write in = %v, want it writable", got)
	}
	log := slog.New(slog.DiscardHandler)
	page, err := BrowseFolder(t.Context(), "hub1", folder, nil, log)
	if err != nil || len(page.GetFolders()) != 2 || !page.GetFolders()[0].GetCantWrite() || page.GetFolders()[0].GetProblem() != "" || page.GetFolders()[1].GetCantWrite() || page.GetWriteProblem() != "" {
		t.Errorf("BrowseFolder = %v, %v; want locked not writable, with no problem, and unlisted not", page, err)
	}
	const needsFix = "needs `sudo homestead fix` on hub1"
	if page, err := BrowseFolder(t.Context(), "hub1", filepath.Join(folder, "locked"), nil, log); err != nil || page.GetWriteProblem() != needsFix || page.GetProblem() != "" {
		t.Errorf("BrowseFolder of the folder the account can't write in = %v, %v; want %q, with no problem", page, err, needsFix)
	}
}

// A folder that can't be listed is an answer, saying why.
func TestBrowseOfAFolderThatCantBeListed(t *testing.T) {
	folder, dataDir := browseTree(t)
	for path, want := range map[string]pb.ShareFolderProblem{
		filepath.Join(folder, "nothing"):  pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_MISSING,
		filepath.Join(folder, "file"):     pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_NOT_A_FOLDER,
		dataDir:                           ownFolder,
		filepath.Join(dataDir, "nothing"): pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_MISSING,
		"/dev":                            pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_DEVICES,
	} {
		if got := browse(t, path, dataDir); got.GetUnlisted() != want || len(got.GetFolders()) != 0 {
			t.Errorf("Browse(%s) = %v, want it unlisted: %v", path, got, want)
		}
	}
}

// Of a folder with more than maxBrowsed folders, the first by name are
// listed, and the answer says there are more.
func TestBrowseListsTheFirstThousand(t *testing.T) {
	folder := t.TempDir()
	for i := range maxBrowsed + 1 {
		if err := os.Mkdir(filepath.Join(folder, fmt.Sprintf("d%04d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	resp := browse(t, folder)
	if len(resp.GetFolders()) != maxBrowsed || !resp.GetMore() || resp.GetFolders()[maxBrowsed-1].GetName() != fmt.Sprintf("d%04d", maxBrowsed-1) {
		t.Errorf("Browse of %d folders lists %d, more %v; want the first %d, and more", maxBrowsed+1, len(resp.GetFolders()), resp.GetMore(), maxBrowsed)
	}
}

// Of a folder of many files and a few folders, the folders are listed.
func TestBrowseListsTheFoldersAmongManyFiles(t *testing.T) {
	folder := t.TempDir()
	for i := range 3000 {
		if err := os.WriteFile(filepath.Join(folder, fmt.Sprintf("f%04d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"zebra", "Apple", "mango"} {
		if err := os.Mkdir(filepath.Join(folder, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	want := []row{{"Apple", noProblem, false, true}, {"mango", noProblem, false, true}, {"zebra", noProblem, false, true}}
	if resp := browse(t, folder); !slices.Equal(rows(resp), want) || resp.GetMore() {
		t.Errorf("Browse of 3000 files and 3 folders = %v, more %v; want %v", rows(resp), resp.GetMore(), want)
	}
}

// A listing stops once its context ends.
func TestBrowseStopsWhenItsContextEnds(t *testing.T) {
	folder, _ := browseTree(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if resp, err := browseFolder(ctx, folder, nil, slog.New(slog.DiscardHandler)); !errors.Is(err, context.Canceled) {
		t.Errorf("Browse with its context ended = %v, %v; want context.Canceled", resp, err)
	}
	if _, err := BrowseFolder(ctx, "hub1", folder, nil, slog.New(slog.DiscardHandler)); err == nil || err.Error() != "hub1 didn't answer" {
		t.Errorf("BrowseFolder with its context ended = %v, want \"hub1 didn't answer\"", err)
	}
}

// A folder whose check fails for a reason of its own, as a dead network
// folder's, is listed as one Homestead can't read, not to be gone into, and
// the reason is logged: the rest are listed.
func TestBrowseRowThatCantBeChecked(t *testing.T) {
	folder := t.TempDir()
	if err := os.Mkdir(filepath.Join(folder, "remote"), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := hostfolder.Open(folder, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var logged strings.Builder
	dead := &fs.PathError{Op: "stat", Path: filepath.Join(folder, "remote"), Err: syscall.ENOTCONN}
	got, listed := folderRow(f, folder, "remote", dead, slog.New(slog.NewTextHandler(&logged, nil)))
	if !listed || got.GetProblem() != cantRead || got.GetCanOpen() {
		t.Errorf("the row of a folder whose check failed = %v, listed %v; want it, Homestead can't read there, not to be gone into", got, listed)
	}
	if !strings.Contains(logged.String(), "remote") || !strings.Contains(logged.String(), syscall.ENOTCONN.Error()) {
		t.Errorf("the log says %q; want the folder and its error", logged.String())
	}
}

// The rows are judged in the folder opened, not by its path again: a
// folder put at that path since leaves them as they were.
func TestBrowseJudgesTheFolderOpened(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes in any folder: the test needs an account a folder shuts out")
	}
	parent := t.TempDir()
	folder := filepath.Join(parent, "media")
	if err := os.MkdirAll(filepath.Join(folder, "films"), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := hostfolder.Open(folder, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := errors.Join(
		os.Rename(folder, filepath.Join(parent, "moved")),
		os.Mkdir(folder, 0o755),
		os.Mkdir(filepath.Join(folder, "films"), 0o500),
	); err != nil {
		t.Fatal(err)
	}
	resp, err := listFolders(t.Context(), f, folder, slog.New(slog.DiscardHandler))
	if err != nil || !slices.Equal(rows(resp), []row{{"films", noProblem, false, true}}) {
		t.Errorf("the listing of a folder moved as it was listed = %v, %v; want the folder opened's films, which can be a share's", resp, err)
	}
}

// A folder whose name isn't UTF-8 is left out, and the rest are listed. A
// file system that refuses such a name, as macOS's does, skips the test.
func TestBrowseLeavesOutANameThatIsntUTF8(t *testing.T) {
	folder := t.TempDir()
	if err := os.Mkdir(filepath.Join(folder, "films\xff"), 0o755); err != nil {
		t.Skipf("this file system refuses a name that isn't UTF-8: %v", err)
	}
	if err := os.Mkdir(filepath.Join(folder, "films"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := rows(browse(t, folder)); !slices.Equal(got, []row{{"films", noProblem, false, true}}) {
		t.Errorf("Browse lists %v, want only films", got)
	}
}

// hub1 lists a folder for a node that may lead, in words for the page; it
// refuses a node that may not, and a path that isn't absolute and clean.
func TestBrowseRemoteFolder(t *testing.T) {
	s := newShareTest(t)
	if err := os.Mkdir(filepath.Join(s.folder, "films"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := s.b.h3Client()
	resp, err := BrowseRemoteFolder(t.Context(), h, s.hub.id, "hub1", s.port.addr, s.folder)
	if err != nil || len(resp.GetFolders()) != 1 || resp.GetFolders()[0].GetName() != "films" || resp.GetFolders()[0].GetProblem() != "" {
		t.Errorf("BrowseRemoteFolder = %v, %v; want films, which can be a share's", resp, err)
	}
	for path, want := range map[string]string{filepath.Join(s.folder, "gone"): "no such folder on hub1", s.hub.dir: "Homestead's own folder"} {
		if resp, err := BrowseRemoteFolder(t.Context(), h, s.hub.id, "hub1", s.port.addr, path); err != nil || resp.GetUnlisted() != want {
			t.Errorf("BrowseRemoteFolder(%s) = %v, %v; want it unlisted: %q", path, resp, err, want)
		}
	}
	parent, err := BrowseRemoteFolder(t.Context(), h, s.hub.id, "hub1", s.port.addr, filepath.Dir(s.hub.dir))
	if err != nil || parent.GetProblem() != "Homestead's own folder" {
		t.Errorf("BrowseRemoteFolder of the folder that holds the data directory = %v, %v; want it listed, Homestead's own", parent, err)
	}
	if _, err := BrowseRemoteFolder(t.Context(), s.a.h3Client(), s.hub.id, "hub1", s.port.addr, s.folder); err == nil || err.Error() != "hub1 refused to list folders" {
		t.Errorf("BrowseRemoteFolder by a node that may not lead = %v, want \"hub1 refused to list folders\"", err)
	}
	client, ctx := s.client(t, s.b)
	_, err = client.Browse(ctx, &pb.ShareServiceBrowseRequest{Path: "srv/media"})
	wantCode(t, "Browse of a relative path", err, connect.CodeInvalidArgument)
	_, err = client.Browse(ctx, &pb.ShareServiceBrowseRequest{Path: filepath.Join(s.folder, strings.Repeat("a", 300))})
	wantCode(t, "Browse of a folder that can't be listed", err, connect.CodeInternal)
	s.port.stop()
	if _, err := BrowseRemoteFolder(t.Context(), h, s.hub.id, "hub1", s.port.addr, s.folder); err == nil || err.Error() != "hub1 is offline" {
		t.Errorf("BrowseRemoteFolder with the node away = %v, want \"hub1 is offline\"", err)
	}
}

// BrowseFolder lists a folder on this node in words for the page.
func TestBrowseFolderOnThisNode(t *testing.T) {
	folder, dataDir := browseTree(t)
	log := slog.New(slog.DiscardHandler)
	resp, err := BrowseFolder(t.Context(), "hub1", filepath.Join(folder, "outer"), []string{dataDir}, log)
	if err != nil || resp.GetProblem() != "Homestead's own folder" || len(resp.GetFolders()) != 1 || resp.GetFolders()[0].GetProblem() != "Homestead's own folder" || resp.GetFolders()[0].GetCanOpen() {
		t.Errorf("BrowseFolder = %v, %v; want the data directory, Homestead's own, not to be gone into", resp, err)
	}
	if resp, err := BrowseFolder(t.Context(), "hub1", filepath.Join(folder, "nothing"), nil, log); err != nil || resp.GetUnlisted() != "no such folder on hub1" {
		t.Errorf("BrowseFolder of nothing = %v, %v; want \"no such folder on hub1\"", resp, err)
	}
	if _, err := problemWords("hub1", pb.ShareFolderProblem(99)); err == nil || err.Error() != "hub1 can't list the folder" {
		t.Errorf("problemWords of an unknown problem = %v, want \"hub1 can't list the folder\"", err)
	}
}
