package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"syscall"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/enumword"
	"github.com/szatmary/homestead/internal/hostfolder"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/rootfix"
	"github.com/szatmary/homestead/internal/shares"
)

// homestead fix's step for network folders (fixShareFolders). The daemon
// lists the writable network folders on this node, each checked as
// the homestead account; the fix gives the account write access to each it
// can't write in, with ACLs (rootfix), once it has opened the folder and
// checked it itself, before it asks: its path by Save's rule, then the
// folder, reached through its symbolic links, by the rule of a share's
// folder and never one of the system's own (rootfix.OpenShareFolder). It
// holds each folder open while it asks, and grants through it: a path
// changed meanwhile changes nothing. The account is the one the daemon
// runs as: its socket's owner. A folder on a filesystem with no ACLs is
// left as it is; on ZFS with ACLs off, the dataset's are turned on first.
// Afterwards the daemon checks each folder again, which its heartbeats
// carry to the page.
//
// The fix also takes access back from each folder in root's record of the
// folders it gave access to (Env.ReadRecord) that no writable network folder has
// any more: a share deleted, made read-only, or moved. It opens and checks
// each the same way, and revokes through it, keeping the folders still
// wanted, and all in them, and search on the folders down to them. A
// folder that is gone, or that lies in one still wanted, has nothing taken
// back. A run changes the record by what it did alone, to the record as
// it is at each change (Env.UpdateRecord), so that two runs at once, as
// the daemon's and one by hand, each keep what the other recorded. It
// adds each folder a grant ran on, whatever the grant left, before the
// first grant runs, so that a run cut short still knows it, and again
// once the grants have run; and each folder still wanted that a revoke
// kept, which keeps the access the fix gave it. It drops each folder whose
// revoke succeeded, and each that is gone. A folder whose revoke failed or
// was refused stays, for the next run to try again, as does one inside a
// folder still wanted. A folder Homestead could write in already, or whose
// grant was refused, is never recorded: its revoke would take access the
// fix never gave.

// mountinfoPath is the file that says what is mounted where, which the fix
// reads on Linux to find a folder's ZFS dataset.
const mountinfoPath = "/proc/self/mountinfo"

// folderGrant is a network folder that the fix gives the homestead account
// write access to, opened and checked.
type folderGrant struct {
	path    string      // the folder, as its share has it
	folder  ShareFolder // open since it was checked
	dataset string      // the ZFS dataset whose ACLs are turned on first; empty for none
	lines   []string    // what the grant does
}

// folderRevoke is a folder in the record that no writable network folder has any
// more, whose access the fix takes back, opened and checked.
type folderRevoke struct {
	path   string      // the folder, as the record has it
	folder ShareFolder // open since it was checked
	lines  []string    // what the revoke does
	gone   bool        // whether the folder is gone, which the record drops
}

// fixShareFolders is the fix of the network folders that the homestead
// account can't write in, and of those in the record that no writable
// share has any more: it shows each grant and revoke, and runs them once
// the user agrees, or at once with --yes, then records the folders it has
// given access to, by the rule above, and has the daemon check the granted
// ones again. It says what it can't fix: a folder macOS keeps from
// Homestead until it has Full Disk Access, which no command gives, and one
// it refuses. It reports whether it found anything to say.
func (c *invocation) fixShareFolders(d *daemonClient, yes bool) (said bool, err error) {
	folders, err := c.shareFolders(d)
	if err != nil {
		why := daemonError(err)
		fmt.Fprintf(c.out, "This machine's daemon didn't list its network folders (%s), so none are fixed.\n", why)
		return true, Reported(fmt.Errorf("the daemon didn't list its network folders (%s)", why))
	}
	recorded, err := c.env.ReadRecord()
	if err != nil {
		return true, fmt.Errorf("read the record of the network folders given access: %w", err)
	}
	var wanted, cantWrite []string
	for _, f := range folders {
		wanted = append(wanted, f.GetPath())
		switch f.GetProblem() {
		case pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_WRITE:
			cantWrite = append(cantWrite, f.GetPath())
		case pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_FULL_DISK_ACCESS:
			fmt.Fprintf(c.out, "%s: %s: needs Full Disk Access: %s\n", doctor.ShareFoldersCheck, f.GetPath(), doctor.FullDiskAccess)
			said = true
		}
	}
	var unwanted []string // the folders recorded that no writable network folder has
	for _, path := range recorded {
		if !slices.Contains(wanted, path) {
			unwanted = append(unwanted, path)
		}
	}
	slices.Sort(unwanted)
	if len(cantWrite) == 0 && len(unwanted) == 0 { // the record stays as it is
		return said, nil
	}
	account, err := c.env.Account(d.socket)
	if err != nil {
		return true, fmt.Errorf("find the account this machine's daemon runs as, by its socket: %w", err)
	}
	var grants []folderGrant
	var revokes []folderRevoke
	defer func() {
		for _, g := range grants {
			err = errors.Join(err, g.folder.Close())
		}
		for _, r := range revokes {
			err = errors.Join(err, r.folder.Close())
		}
	}()
	var failed []error       // what failed, folder by folder, which the fix has said
	zfs := map[string]bool{} // the datasets with ACLs off, which the first grant on each turns on
	var gone []string        // the folders recorded that are gone
	for _, path := range cantWrite {
		g, why, err := c.grantFor(d, path, account, zfs)
		if err != nil {
			return true, err
		}
		if why != "" {
			fmt.Fprintf(c.out, "%s: %s: %s; left as it is\n", doctor.ShareFoldersCheck, path, why)
			failed = append(failed, folderFailed(path, why))
			continue
		}
		grants = append(grants, g)
	}
	for _, path := range unwanted {
		r, why, err := c.revokeFor(d, path, wanted)
		if err != nil {
			return true, err
		}
		switch {
		case why != "":
			fmt.Fprintf(c.out, "%s: %s: %s; its access is left as it is\n", doctor.ShareFoldersCheck, path, why)
			failed = append(failed, folderFailed(path, why))
		case r.gone:
			gone = append(gone, path)
		case r.folder != nil:
			r.lines = r.folder.DescribeRevoke(account)
			revokes = append(revokes, r)
		}
	}
	said = said || len(failed) > 0
	if len(grants) == 0 && len(revokes) == 0 {
		return said, errors.Join(append(failed, c.record(nil, gone))...)
	}
	for _, g := range grants {
		fmt.Fprintf(c.out, "%s: Homestead can't write %s\n", doctor.ShareFoldersCheck, g.path)
		if g.dataset != "" {
			fmt.Fprintf(c.out, "  %s\n", doctor.CommandLine(rootfix.ZFSACLCommand(g.dataset)))
		}
		for _, line := range g.lines {
			fmt.Fprintf(c.out, "  %s\n", line)
		}
	}
	for _, r := range revokes {
		fmt.Fprintf(c.out, "%s: Homestead no longer needs %s\n", doctor.ShareFoldersCheck, r.path)
		for _, line := range r.lines {
			fmt.Fprintf(c.out, "  %s\n", line)
		}
	}
	question := "Change Homestead's access to these?"
	switch {
	case len(revokes) == 0:
		question = "Give Homestead write access to these?"
	case len(grants) == 0:
		question = "Take Homestead's access off these?"
	}
	if agreed, err := c.agree(question, yes); !agreed || err != nil {
		return true, errors.Join(append(failed, err)...)
	}
	var granted []string
	for _, g := range grants {
		granted = append(granted, g.path)
	}
	// Recorded first: a run cut short in a grant, as at the helper's time
	// limit or on Ctrl-C, still knows what it gave.
	if err := c.record(granted, nil); err != nil {
		return true, errors.Join(append(failed, err)...)
	}
	for _, g := range grants {
		if g.dataset != "" {
			if err := c.runCommands([][]string{rootfix.ZFSACLCommand(g.dataset)}); err != nil {
				return true, err
			}
			fmt.Fprintf(c.out, "%s: ACLs are on for %s now\n", doctor.ShareFoldersCheck, g.dataset)
		}
		left := g.folder.Grant(account)
		words := left.Words()
		if words != "" {
			fmt.Fprintf(c.out, "%s: %s: %s\n", doctor.ShareFoldersCheck, g.path, words)
		}
		if left.Failed > 0 {
			failed = append(failed, folderFailed(g.path, words))
		}
	}
	add, drop := granted, gone
	for _, r := range revokes {
		left, kept := r.folder.Revoke(account, wanted)
		add = append(add, kept...)
		switch words := left.Words(); {
		case left.Failed > 0:
			fmt.Fprintf(c.out, "%s: %s: %s\n", doctor.ShareFoldersCheck, r.path, words)
			failed = append(failed, folderFailed(r.path, words))
		case words != "":
			drop = append(drop, r.path)
			fmt.Fprintf(c.out, "%s: %s: access taken back; %s\n", doctor.ShareFoldersCheck, r.path, words)
		default:
			drop = append(drop, r.path)
			fmt.Fprintf(c.out, "%s: %s: access taken back\n", doctor.ShareFoldersCheck, r.path)
		}
	}
	failed = append(failed, c.record(add, drop))
	if len(grants) > 0 {
		failed = append(failed, c.checkAgain(d, grants))
	}
	return true, errors.Join(failed...)
}

// record adds the folders of add to root's record of the network folders
// given access, and drops those of drop, as it is now; it leaves it alone
// if there are none.
func (c *invocation) record(add, drop []string) error {
	if len(add) == 0 && len(drop) == 0 {
		return nil
	}
	if err := c.env.UpdateRecord(add, drop); err != nil {
		return fmt.Errorf("record the network folders given access: %w", err)
	}
	return nil
}

// folderFailed is what failed for the network folder at path, in words, which
// the fix has said: a Reported error.
func folderFailed(path, words string) error {
	return Reported(fmt.Errorf("%s: %s: %s", doctor.ShareFoldersCheck, path, words))
}

// shareFolders returns the writable network folders on this node, as
// the daemon lists them, each checked at the call. A path that breaks
// Save's rule is said, by its error, which never holds a control
// character, and left out.
func (c *invocation) shareFolders(d *daemonClient) ([]*pb.LocalShareFolder, error) {
	resp, err := d.local.ShareFolders(context.Background(), &pb.LocalServiceShareFoldersRequest{})
	if err != nil {
		return nil, err
	}
	var out []*pb.LocalShareFolder
	for _, f := range resp.GetFolders() {
		if err := shares.CheckPath(f.GetPath()); err != nil {
			fmt.Fprintf(c.out, "%s: a folder the daemon sent: %v\n", doctor.ShareFoldersCheck, err)
			continue
		}
		out = append(out, f)
	}
	return out, nil
}

// grantFor opens path, a network folder, and checks it, and returns the
// grant of write access to account, the daemon's, through it, or why the
// fix leaves it as it is, in a few words: the rule refuses it, it leads to
// a path that breaks Save's rule, or its filesystem keeps no POSIX ACLs. A
// ZFS dataset with ACLs off has them turned on first, once: zfs holds the
// datasets with ACLs off that an earlier grant turns them on for.
func (c *invocation) grantFor(d *daemonClient, path string, account rootfix.Account, zfs map[string]bool) (g folderGrant, why string, err error) {
	f, err := c.env.OpenShareFolder(path, nodefiles.OwnDirs(d.dir))
	if err != nil {
		return folderGrant{}, ruleWords(err), nil
	}
	defer func() {
		if why != "" || err != nil {
			err = errors.Join(err, f.Close())
		}
	}()
	if err := shares.CheckPath(f.Path()); err != nil {
		return folderGrant{}, "leads to a path that breaks the rule: " + err.Error(), nil
	}
	g = folderGrant{path: path, folder: f}
	zfsOff := false
	if c.env.Linux {
		text, err := c.readFile(mountinfoPath)
		if err != nil {
			return folderGrant{}, "", fmt.Errorf("read what is mounted where: %w", err)
		}
		m, err := rootfix.MountByID(text, f.MountID())
		if err != nil {
			return folderGrant{}, "", fmt.Errorf("find the mount of %s in %s: %w", f.Path(), mountinfoPath, err)
		}
		if m.Type == "zfs" {
			acltype, err := c.zfsACLType(m.Source)
			if err != nil {
				return folderGrant{}, "", err
			}
			off, posix := rootfix.ZFSACLState(acltype)
			switch {
			case off && !zfs[m.Source]:
				zfs[m.Source], g.dataset = true, m.Source
			case !off && !posix:
				return folderGrant{}, "its ZFS dataset's ACLs are " + strconv.Quote(acltype), nil
			}
			zfsOff = off
		}
	}
	if !zfsOff {
		switch keeps, err := f.KeepsACLs(); {
		case err != nil:
			return folderGrant{}, "", fmt.Errorf("find whether the filesystem of %s keeps ACLs: %w", f.Path(), err)
		case !keeps:
			return folderGrant{}, "its filesystem has no ACLs", nil
		}
	}
	if g.lines, err = f.Describe(account); err != nil {
		return folderGrant{}, "", err
	}
	return g, "", nil
}

// revokeFor opens path, a folder in the record that no writable network folder
// has any more, and checks it, by the rule grantFor opens a network folder by,
// and returns the revoke of the account's access through it; or why the fix
// leaves it as it is, in a few words: the rule refuses it. A folder that is
// gone, that is one of wanted or lies in one, or whose filesystem keeps no
// ACLs, has nothing to take back: the revoke returned has no folder, and says
// whether the folder is gone.
func (c *invocation) revokeFor(d *daemonClient, path string, wanted []string) (r folderRevoke, why string, err error) {
	f, err := c.env.OpenShareFolder(path, nodefiles.OwnDirs(d.dir))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return folderRevoke{path: path, gone: true}, "", nil
	case err != nil:
		return folderRevoke{}, ruleWords(err), nil
	}
	nothing := true
	defer func() {
		if nothing || err != nil {
			err = errors.Join(err, f.Close())
		}
	}()
	within, err := f.Within(wanted)
	if err != nil {
		return folderRevoke{}, "", fmt.Errorf("find whether %s lies in a network folder: %w", f.Path(), err)
	}
	if within {
		return folderRevoke{}, "", nil
	}
	keeps, err := f.KeepsACLs()
	if err != nil {
		return folderRevoke{}, "", fmt.Errorf("find whether the filesystem of %s keeps ACLs: %w", f.Path(), err)
	}
	if !keeps {
		return folderRevoke{}, "", nil
	}
	nothing = false
	return folderRevoke{path: path, folder: f}, "", nil
}

// zfsACLType returns the acltype of dataset, a ZFS dataset, as zfs gets
// it.
func (c *invocation) zfsACLType(dataset string) (string, error) {
	var out bytes.Buffer
	command := rootfix.ZFSACLTypeCommand(dataset)
	if err := c.env.Run(context.Background(), command, &out); err != nil {
		return "", fmt.Errorf("%s failed: %w", doctor.CommandLine(command), err)
	}
	return strings.TrimSpace(out.String()), nil
}

// ruleWords is err, the refusal of a network folder as the fix opens it, in
// a few words.
func ruleWords(err error) string {
	switch {
	case errors.As(err, new(*hostfolder.SystemFolderError)):
		return "a system folder"
	case errors.Is(err, hostfolder.ErrDevices):
		return "a device folder"
	case errors.As(err, new(*hostfolder.OwnFolderError)):
		return "Homestead's own folder"
	case errors.Is(err, hostfolder.ErrChanged):
		return "changed as it was checked"
	case errors.Is(err, fs.ErrNotExist):
		return "no such folder"
	case errors.Is(err, syscall.ENOTDIR):
		return "not a folder"
	}
	return "can't be checked: " + strconv.Quote(err.Error())
}

// checkAgain has the daemon check the folders of grants again, once they
// have run, and says how each stands: each that still can't be written in
// is in its Reported error.
func (c *invocation) checkAgain(d *daemonClient, grants []folderGrant) error {
	after, err := c.shareFolders(d)
	if err != nil {
		why := daemonError(err)
		fmt.Fprintf(c.out, "This machine's daemon didn't check its network folders again (%s).\n", why)
		return Reported(fmt.Errorf("the daemon didn't check its network folders again (%s)", why))
	}
	var still []error
	for _, g := range grants {
		words, ok := "no longer a writable network folder here", true
		for _, f := range after {
			if f.GetPath() != g.path {
				continue
			}
			switch p := f.GetProblem(); p {
			case pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_UNSPECIFIED:
				words = "Homestead can write there now"
			case pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_WRITE:
				words, ok = "Homestead still can't write there", false
			default:
				words, ok = "still can't be used: "+enumword.Plain(p), false
			}
		}
		fmt.Fprintf(c.out, "%s: %s: %s\n", doctor.ShareFoldersCheck, g.path, words)
		if !ok {
			still = append(still, folderFailed(g.path, words))
		}
	}
	return errors.Join(still...)
}
