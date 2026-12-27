package cli

import (
	"archive/tar"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/szatmary/homestead/internal/imagebuild"
)

// build is `homestead build FOLDER -t REPOSITORY:TAG [--platform PLATFORM]`:
// it sends the folder to the cluster, which builds its image, and prints the
// build's output as it comes.
func (c *invocation) build(args []string) error {
	var image, platform string
	folder, err := c.parse("build", args, Operand{Name: "FOLDER"}, func(flags *flag.FlagSet) {
		flags.StringVar(&image, "t", "", "the image's REPOSITORY:TAG")
		flags.StringVar(&platform, "platform", "", "linux/arm64 or linux/amd64")
	})
	if err != nil {
		return err
	}
	repo, tag, err := imageNamed("build -t", image)
	if err != nil {
		return err
	}
	files := os.DirFS(folder)
	if err := buildable(folder, files); err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()

	src, w := io.Pipe()
	packed := make(chan error, 1)
	go func() {
		err := pack(w, files)
		w.CloseWithError(err)
		packed <- err
	}()
	_, err = imagebuild.Call(context.Background(), r.images.Build, imagebuild.Request{Repository: repo, Tag: tag, Platform: platform}, src, c.out)
	// Call has closed src: pack fails so if the call ended before it did.
	if packErr := <-packed; packErr != nil && !errors.Is(packErr, io.ErrClosedPipe) {
		return fmt.Errorf("read %s: %w", folder, packErr)
	}
	if err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Image %s:%s is built.\n", repo, tag)
	return nil
}

// buildable returns an error unless files, those of folder, hold a
// Containerfile or a Dockerfile.
func buildable(folder string, files fs.FS) error {
	if _, err := os.Stat(folder); err != nil {
		return err
	}
	for _, name := range []string{"Containerfile", "Dockerfile"} {
		if _, err := fs.Stat(files, name); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return fmt.Errorf("no Containerfile or Dockerfile in %s", folder)
}

// pack writes files to w as a tar archive: folders, regular files and
// symlinks, with their modes, all of them root's, as whoever sends them is
// no one in the build. It leaves out sockets, which an archive can't hold:
// git, for one, may keep one in its folder.
func pack(w io.Writer, files fs.FS) error {
	archive := tar.NewWriter(w)
	err := fs.WalkDir(files, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." || entry.Type() == fs.ModeSocket {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		var target string
		if entry.Type() == fs.ModeSymlink {
			if target, err = fs.ReadLink(files, name); err != nil {
				return err
			}
		}
		header, err := tar.FileInfoHeader(info, target)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		header.Name = name
		if entry.IsDir() {
			header.Name += "/"
		}
		header.Uid, header.Gid, header.Uname, header.Gname = 0, 0, "", ""
		if err := archive.WriteHeader(header); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		file, err := files.Open(name)
		if err != nil {
			return err
		}
		defer file.Close()
		n, err := io.Copy(archive, file)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if n < header.Size {
			return fmt.Errorf("%s shrank as it was read", name)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return archive.Close()
}
