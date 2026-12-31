package cli

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"golang.org/x/term"

	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/rootfix"
	"github.com/szatmary/homestead/internal/rootfolder"
	"github.com/szatmary/homestead/internal/transport"
)

// ProcessEnv returns the Env of this process, on this machine, whose
// connections dialer opens: the system's data directory, the user's config
// directory, which a command asks os.UserConfigDir for when it needs it,
// whether standard input is a terminal, whether this is Linux, whether this
// is root, and how homestead fix runs commands, writes files and looks at
// the machine. Both binaries run the tool with it: homestead, which adds its
// Version, and homestead-fix, which runs homestead fix alone.
func ProcessEnv(dialer transport.Dialer) Env {
	record := rootfix.Record{Folder: rootfolder.Folder{Dir: rootfolder.Path, Owner: 0}}
	return Env{
		DataDir:         nodefiles.DefaultDir(),
		Sleep:           time.Sleep,
		Now:             time.Now,
		Dialer:          dialer,
		IsTerminal:      term.IsTerminal(int(os.Stdin.Fd())),
		Linux:           runtime.GOOS == "linux",
		Root:            os.Geteuid() == 0,
		LookupEnv:       os.LookupEnv,
		Run:             runCommand,
		FS:              os.DirFS("/"),
		ACL:             devices.ReadACL,
		LookPath:        exec.LookPath,
		OpenShareFolder: openShareFolder,
		Account:         rootfix.AccountOf,
		ReadRecord:      record.Read,
		UpdateRecord:    record.Update,
		WriteFile:       writeFile,
	}
}

// openShareFolder is rootfix.OpenShareFolder, as homestead fix opens a
// share's folder.
func openShareFolder(path string, ownDirs []string) (ShareFolder, error) {
	f, err := rootfix.OpenShareFolder(path, ownDirs)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// writeFile writes text to the file at path whole, with exactly mode, which
// neither the umask nor the mode of a file there before changes: it writes a
// file beside it, whose name doesn't end as path's does, gives it mode, and
// renames it over path.
func writeFile(path string, text []byte, mode fs.FileMode) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.Remove(f.Name()))
		}
	}()
	_, err = f.Write(text)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// runCommand runs the command that args is, with its output on out, and
// returns its error.
func runCommand(ctx context.Context, args []string, out io.Writer) error {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdout, cmd.Stderr = out, out
	return cmd.Run()
}
