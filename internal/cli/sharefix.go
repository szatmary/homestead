package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strconv"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/hostfolder"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/rootfix"
	"github.com/szatmary/homestead/internal/shares"
)

// homestead fix's step for share folders (fixShareFolders). The daemon
// lists the folders of the writable shares on this node, each checked as
// the homestead account; the fix gives the account write access to each it
// can't write in, with ACLs (rootfix), once it has checked the folder
// itself: its path by Save's rule, resolved through its symbolic links, no
// system folder (rootfix.SystemFolder), and one the rule of a share's folder
// takes (hostfolder). The account is the one the daemon runs as: its
// socket's owner. A folder on a filesystem with no ACLs is left as it is;
// on ZFS with ACLs off, the dataset's are turned on first. Afterwards the
// daemon checks each folder again, which its heartbeats carry to the page.

// mountinfoPath is the file that says what is mounted where, which the fix
// reads on Linux to find a folder's ZFS dataset.
const mountinfoPath = "/proc/self/mountinfo"

// shareFoldersCheck is the Doctor's check that the step fixes, which its
// lines start with.
const shareFoldersCheck = "Share folders"

// folderGrant is what the fix runs to give the homestead account write
// access to a share's folder.
type folderGrant struct {
	path     string     // the folder, as its share has it
	dataset  string     // the ZFS dataset whose ACLs the first command turns on; empty for none
	commands [][]string // in order
}

// fixShareFolders is the fix of the share folders that the homestead
// account can't write in, which it shows, and gives write access to once
// the user agrees, or at once with --yes, before it has the daemon check
// them again. It says what it can't fix: a folder macOS keeps from
// Homestead until it has Full Disk Access, which no command gives, and one
// it refuses. It reports whether it found anything to say.
func (c *invocation) fixShareFolders(d *daemonClient, yes bool) (bool, error) {
	folders, err := c.shareFolders(d)
	if err != nil {
		fmt.Fprintf(c.out, "This machine's daemon didn't list its share folders (%s), so none are fixed.\n", daemonError(err))
		return true, nil
	}
	said := false
	var cantWrite []string
	for _, f := range folders {
		switch f.GetProblem() {
		case pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_WRITE:
			cantWrite = append(cantWrite, f.GetPath())
		case pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_FULL_DISK_ACCESS:
			fmt.Fprintf(c.out, "%s: %s: needs Full Disk Access: %s\n", shareFoldersCheck, f.GetPath(), doctor.FullDiskAccess)
			said = true
		}
	}
	if len(cantWrite) == 0 {
		return said, nil
	}
	account, _, err := c.env.Owner(d.socket)
	if err != nil {
		return true, fmt.Errorf("find the account this machine's daemon runs as, by its socket: %w", err)
	}
	var grants []folderGrant
	var refused error
	zfs := map[string]bool{} // the datasets whose ACLs a grant turns on
	for _, path := range cantWrite {
		g, why, err := c.grantFor(d, path, account, zfs)
		if err != nil {
			return true, err
		}
		if why != "" {
			fmt.Fprintf(c.out, "%s: %s: %s; left as it is\n", shareFoldersCheck, path, why)
			refused = ErrReported
			continue
		}
		grants = append(grants, g)
	}
	if len(grants) == 0 {
		return true, refused
	}
	install, err := c.setfaclInstall()
	if err != nil {
		return true, err
	}
	for _, g := range grants {
		fmt.Fprintf(c.out, "%s: Homestead can't write %s\n", shareFoldersCheck, g.path)
		for _, command := range g.commands {
			fmt.Fprintf(c.out, "  %s\n", doctor.CommandLine(command))
		}
	}
	if agreed, err := c.agree("Give Homestead write access to these?", yes); !agreed || err != nil {
		return true, errors.Join(refused, err)
	}
	if err := c.runCommands(install); err != nil {
		return true, err
	}
	for _, g := range grants {
		if err := c.runCommands(g.commands); err != nil {
			return true, err
		}
		if g.dataset != "" {
			fmt.Fprintf(c.out, "%s: ACLs are on for %s now\n", shareFoldersCheck, g.dataset)
		}
	}
	return true, errors.Join(refused, c.checkAgain(d, grants))
}

// shareFolders returns the folders of the writable shares on this node, as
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
			fmt.Fprintf(c.out, "%s: a folder the daemon sent: %v\n", shareFoldersCheck, err)
			continue
		}
		out = append(out, f)
	}
	return out, nil
}

// grantFor returns what gives account, the daemon's, write access to path,
// a share's folder, or why the fix leaves it as it is, in a few words: it
// leads nowhere, to a system folder, or to one the rule of a share's folder
// refuses, or its filesystem keeps no ACLs. The commands are for the folder
// path leads to, which they walk with no link followed. A ZFS dataset with
// ACLs off has them turned on first, once: zfs holds the datasets earlier
// grants turn them on for.
func (c *invocation) grantFor(d *daemonClient, path, account string, zfs map[string]bool) (folderGrant, string, error) {
	resolved, err := c.env.Resolve(path)
	if err != nil {
		return folderGrant{}, "can't be followed: " + strconv.Quote(err.Error()), nil
	}
	if err := shares.CheckPath(resolved); err != nil {
		return folderGrant{}, "leads to a path that breaks the rule: " + err.Error(), nil
	}
	if rootfix.SystemFolder(path) || rootfix.SystemFolder(resolved) {
		return folderGrant{}, "a system folder", nil
	}
	if err := c.env.CheckFolder(resolved, nodefiles.OwnDirs(d.dir)); err != nil {
		return folderGrant{}, ruleWords(err), nil
	}
	g := folderGrant{path: path}
	if c.env.Linux {
		text, err := c.readFile(mountinfoPath)
		if err != nil {
			return folderGrant{}, "", fmt.Errorf("read what is mounted where: %w", err)
		}
		m, err := rootfix.MountOf(text, resolved)
		if err != nil {
			return folderGrant{}, "", fmt.Errorf("read what is mounted where, from %s: %w", mountinfoPath, err)
		}
		if m.ZFSWithoutACLs() && !zfs[m.Source] {
			zfs[m.Source] = true
			g.dataset, g.commands = m.Source, [][]string{rootfix.ZFSACLCommand(m.Source)}
		}
		if !m.ZFSWithoutACLs() {
			if why, err := c.noACLs(resolved); why != "" || err != nil {
				return folderGrant{}, why, err
			}
		}
		owner, group, err := c.env.Owner(resolved)
		if err != nil {
			return folderGrant{}, "", fmt.Errorf("find who owns %s: %w", resolved, err)
		}
		g.commands = append(g.commands, rootfix.LinuxShareCommands(resolved, account, owner, group)...)
		return g, "", nil
	}
	if why, err := c.noACLs(resolved); why != "" || err != nil {
		return folderGrant{}, why, err
	}
	g.commands = rootfix.MacShareCommands(resolved, account)
	return g, "", nil
}

// noACLs returns why the fix leaves dir as it is if its filesystem keeps no
// ACLs, in a few words; "" if it keeps them.
func (c *invocation) noACLs(dir string) (string, error) {
	keeps, err := c.env.ACLs(dir)
	switch {
	case err != nil:
		return "", fmt.Errorf("find whether the filesystem of %s keeps ACLs: %w", dir, err)
	case !keeps:
		return "its filesystem has no ACLs", nil
	}
	return "", nil
}

// ruleWords is err, the rule of a share's folder refusing one, in a few
// words.
func ruleWords(err error) string {
	switch {
	case errors.Is(err, hostfolder.ErrDevices):
		return "a device folder"
	case errors.As(err, new(*hostfolder.OwnFolderError)):
		return "Homestead's own folder"
	case errors.Is(err, fs.ErrNotExist):
		return "no such folder"
	}
	return "can't be checked: " + strconv.Quote(err.Error())
}

// setfaclInstall returns the commands that install setfacl, on Linux, if it
// is missing: the grants run it. A system rootfix has no command for is
// told to install it by hand, as ErrReported.
func (c *invocation) setfaclInstall() ([][]string, error) {
	if !c.env.Linux {
		return nil, nil
	}
	if _, err := c.env.LookPath("setfacl"); err == nil {
		return nil, nil
	}
	osRelease, err := c.osRelease()
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(c.out, "%s: setfacl is not installed\n", shareFoldersCheck)
	commands, ok := rootfix.InstallCommands(osRelease, rootfix.Acl)
	if !ok {
		fmt.Fprintln(c.out, "  install your distribution's acl package")
		return nil, ErrReported
	}
	for _, command := range commands {
		fmt.Fprintf(c.out, "  %s\n", doctor.CommandLine(command))
	}
	return commands, nil
}

// checkAgain has the daemon check the folders of grants again, once they
// have run, and says how each stands: ErrReported if one still can't be
// written in.
func (c *invocation) checkAgain(d *daemonClient, grants []folderGrant) error {
	after, err := c.shareFolders(d)
	if err != nil {
		fmt.Fprintf(c.out, "This machine's daemon didn't check its share folders again (%s).\n", daemonError(err))
		return ErrReported
	}
	var still error
	for _, g := range grants {
		words := "no longer a writable share's here"
		for _, f := range after {
			if f.GetPath() != g.path {
				continue
			}
			switch p := f.GetProblem(); p {
			case pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_UNSPECIFIED:
				words = "Homestead can write there now"
			case pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_WRITE:
				words, still = "Homestead still can't write there", ErrReported
			default:
				words, still = "still can't be used: "+plain(p), ErrReported
			}
		}
		fmt.Fprintf(c.out, "%s: %s: %s\n", shareFoldersCheck, g.path, words)
	}
	return still
}
