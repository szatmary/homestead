// Package ociregistrytest keeps a registry's files, in the tests of what
// pushes images to one.
package ociregistrytest

import (
	"io/fs"
	"os"
	"path/filepath"

	"github.com/szatmary/homestead/internal/ociregistry"
)

// Folder is the registry's Files over a folder of the test's own.
type Folder string

func (d Folder) path(name string) string { return filepath.Join(string(d), name) }

func (d Folder) Stat(name string) (fs.FileInfo, error) { return os.Stat(d.path(name)) }

func (d Folder) Open(name string) (ociregistry.ReadFile, error) {
	f, err := os.Open(d.path(name))
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return sizedFile{f, info.Size()}, nil
}

type sizedFile struct {
	*os.File
	size int64
}

func (f sizedFile) Size() int64 { return f.size }

func (d Folder) Create(name string) (ociregistry.WriteFile, error) {
	if err := os.MkdirAll(filepath.Dir(d.path(name)), 0o755); err != nil {
		return nil, err
	}
	return os.OpenFile(d.path(name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
}

func (d Folder) Append(name string) (ociregistry.WriteFile, error) {
	return os.OpenFile(d.path(name), os.O_WRONLY|os.O_APPEND, 0)
}

func (d Folder) Rename(from, to string) error {
	if err := os.MkdirAll(filepath.Dir(d.path(to)), 0o755); err != nil {
		return err
	}
	return os.Rename(d.path(from), d.path(to))
}

func (d Folder) Remove(name string) error { return os.Remove(d.path(name)) }

func (d Folder) ReadDir(name string) ([]fs.DirEntry, error) { return os.ReadDir(d.path(name)) }
