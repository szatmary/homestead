package ociregistry

import (
	"io/fs"
	"os"
	"path/filepath"
)

// dirFiles is a Files over a folder of the test's own. Its Rename syncs the
// folder it renames into, so the new name is durable when it returns, as a
// Cluster folder's is.
type dirFiles string

func (d dirFiles) path(name string) string {
	return filepath.Join(string(d), filepath.FromSlash(name))
}

func (d dirFiles) Stat(name string) (fs.FileInfo, error) { return os.Stat(d.path(name)) }

func (d dirFiles) Open(name string) (ReadFile, error) {
	f, err := os.Open(d.path(name))
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return dirFile{f, info.Size()}, nil
}

// dirFile is a file open to read, and its size when it was opened.
type dirFile struct {
	*os.File
	size int64
}

func (f dirFile) Size() int64 { return f.size }

func (d dirFiles) Create(name string) (WriteFile, error) {
	p := d.path(name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, err
	}
	return os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
}

func (d dirFiles) Append(name string) (WriteFile, error) {
	return os.OpenFile(d.path(name), os.O_WRONLY|os.O_APPEND, 0)
}

func (d dirFiles) Rename(from, to string) error {
	dir := filepath.Dir(d.path(to))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.Rename(d.path(from), d.path(to)); err != nil {
		return err
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func (d dirFiles) Remove(name string) error { return os.Remove(d.path(name)) }

func (d dirFiles) ReadDir(name string) ([]fs.DirEntry, error) { return os.ReadDir(d.path(name)) }
