package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// manifestLimit is how long a manifest, or its signature, may take to come.
const manifestLimit = 30 * time.Second

// The failures of a Fetcher that the caller may tell apart.
var (
	ErrUnreachable = errors.New("can't reach the releases")
	ErrNoRelease   = errors.New("no such release")
)

// Fetcher downloads releases from BaseURL, laid out as GitHub does: the files
// of a release under download/TAG/, and those of the newest full release,
// which is never a pre-release, under latest/download/. Its requests say
// nothing of the node or its cluster. An error is a few words, with no URL and
// no path.
type Fetcher struct {
	Client  *http.Client
	BaseURL string
	// Verify is release.Verify, or, for tests, which sign with keys of their
	// own, one that takes those.
	Verify func(manifest, sig []byte) (Manifest, error)
}

// GitHub returns the Fetcher of Homestead's own releases.
func GitHub() *Fetcher {
	return &Fetcher{Client: http.DefaultClient, BaseURL: "https://github.com/szatmary/homestead/releases", Verify: Verify}
}

// Latest returns the manifest of the newest full release, once its signature
// holds. It downloads nothing more.
func (f *Fetcher) Latest(ctx context.Context) (Manifest, error) {
	m, _, _, err := f.manifest(ctx, "latest/download")
	return m, err
}

// Release is Latest for the release version, which may be a pre-release.
func (f *Fetcher) Release(ctx context.Context, version string) (Manifest, error) {
	m, _, _, err := f.release(ctx, version)
	return m, err
}

// Stage downloads the release version for system, as OS-ARCH, to the stage
// folder of the daemon whose data directory is dataDir (StageDir), which it
// empties first. The archive goes to the disk as it comes, under a name of its
// own until its checksum holds, and the manifest comes last: once it is there
// the release is whole. A failure leaves nothing.
func (f *Fetcher) Stage(ctx context.Context, version, system, dataDir string) error {
	m, manifest, sig, err := f.release(ctx, version)
	if err != nil {
		return err
	}
	if err := ClearStage(dataDir); err != nil {
		return err
	}
	if err := f.stage(ctx, m, manifest, sig, system, StageDir(dataDir)); err != nil {
		return errors.Join(err, ClearStage(dataDir))
	}
	return nil
}

// Staged reports whether the stage folder of the daemon whose data directory is
// dataDir holds a release: homestead-fix takes it out as it begins to install
// it.
func Staged(dataDir string) (bool, error) {
	_, err := os.Lstat(filepath.Join(StageDir(dataDir), ManifestName))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// ClearStage removes the stage folder of the daemon whose data directory is
// dataDir, if there is one.
func ClearStage(dataDir string) error {
	return storeError(os.RemoveAll(StageDir(dataDir)))
}

// stage puts the release m, whose manifest's file and signature are manifest
// and sig, in a new folder dir.
func (f *Fetcher) stage(ctx context.Context, m Manifest, manifest, sig []byte, system, dir string) error {
	name := ArchiveName(system)
	sum, err := m.Sum(name)
	if err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return storeError(err)
	}
	if err := f.archive(ctx, m.Version, name, sum, filepath.Join(dir, name)); err != nil {
		return err
	}
	for _, file := range []struct {
		name string
		body []byte
	}{{SignatureName, sig}, {ManifestName, manifest}} {
		path := filepath.Join(dir, file.name)
		if err := os.WriteFile(path+unfinished, file.body, 0o600); err != nil {
			return storeError(err)
		}
		if err := os.Rename(path+unfinished, path); err != nil {
			return storeError(err)
		}
	}
	return nil
}

// unfinished follows the name of a staged file until it is whole.
const unfinished = ".part"

// archive downloads the file name of the release version to path, once its
// SHA-256 is sum.
func (f *Fetcher) archive(ctx context.Context, version, name, sum, path string) (err error) {
	body, err := f.open(ctx, tagFolder(version), name)
	if err != nil {
		return err
	}
	defer body.Close() // open for reading: nothing is lost
	file, err := os.OpenFile(path+unfinished, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return storeError(err)
	}
	defer func() {
		// Closed already, unless something failed.
		if closeErr := file.Close(); !errors.Is(closeErr, fs.ErrClosed) {
			err = errors.Join(err, storeError(closeErr))
		}
	}()
	hash := sha256.New()
	switch n, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(body, MaxArchive+1)); {
	case err != nil:
		return storeError(err)
	case n > MaxArchive:
		return fmt.Errorf("%s is too large", name)
	case hex.EncodeToString(hash.Sum(nil)) != sum:
		return fmt.Errorf("%s is damaged", name)
	}
	if err := file.Close(); err != nil {
		return storeError(err)
	}
	return storeError(os.Rename(path+unfinished, path))
}

// release returns the manifest of the release version, with its file and its
// signature's.
func (f *Fetcher) release(ctx context.Context, version string) (m Manifest, manifest, sig []byte, err error) {
	if err := CheckVersion(version); err != nil {
		return Manifest{}, nil, nil, err
	}
	m, manifest, sig, err = f.manifest(ctx, tagFolder(version))
	if err != nil {
		return Manifest{}, nil, nil, err
	}
	if m.Version != version {
		return Manifest{}, nil, nil, fmt.Errorf("%s holds %s", version, m.Version)
	}
	return m, manifest, sig, nil
}

// tagFolder is where the files of the release version are, under BaseURL.
func tagFolder(version string) string { return "download/" + url.PathEscape(version) }

// manifest returns the manifest in folder, once its signature holds, with its
// file and its signature's.
func (f *Fetcher) manifest(ctx context.Context, folder string) (m Manifest, manifest, sig []byte, err error) {
	ctx, cancel := context.WithTimeout(ctx, manifestLimit)
	defer cancel()
	if manifest, err = f.small(ctx, folder, ManifestName); err != nil {
		return Manifest{}, nil, nil, err
	}
	if sig, err = f.small(ctx, folder, SignatureName); err != nil {
		return Manifest{}, nil, nil, err
	}
	if m, err = f.Verify(manifest, sig); err != nil {
		return Manifest{}, nil, nil, err
	}
	return m, manifest, sig, nil
}

// small returns the content of the file name in folder, of at most
// MaxManifest bytes.
func (f *Fetcher) small(ctx context.Context, folder, name string) ([]byte, error) {
	body, err := f.open(ctx, folder, name)
	if err != nil {
		return nil, err
	}
	defer body.Close() // open for reading: nothing is lost
	var b bytes.Buffer
	if _, err := io.Copy(&b, io.LimitReader(body, MaxManifest+1)); err != nil {
		return nil, err
	}
	if b.Len() > MaxManifest {
		return nil, fmt.Errorf("%s is too large", name)
	}
	return b.Bytes(), nil
}

// open asks for the file name in folder, and returns its content as it comes.
func (f *Fetcher) open(ctx context.Context, folder, name string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.BaseURL+"/"+folder+"/"+name, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "homestead")
	resp, err := f.Client.Do(req)
	if err != nil {
		if e, ok := errors.AsType[*url.Error](err); ok {
			err = e.Err
		}
		return nil, fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return download{resp.Body}, nil
	case http.StatusNotFound:
		err = ErrNoRelease
	default:
		err = fmt.Errorf("%w: it answered %d", ErrUnreachable, resp.StatusCode)
	}
	return nil, errors.Join(err, resp.Body.Close())
}

// download is the body of an answer, whose failures are ErrUnreachable's.
type download struct{ io.ReadCloser }

func (d download) Read(p []byte) (int, error) {
	n, err := d.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		err = fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
	return n, err
}

// storeError is err as Stage gives it: what the disk failed with, without the
// path, which would leave no room for it. Another error is as it is.
func storeError(err error) error {
	if e, ok := errors.AsType[*fs.PathError](err); ok {
		err = e.Err
	} else if e, ok := errors.AsType[*os.LinkError](err); ok {
		err = e.Err
	} else {
		return err
	}
	return fmt.Errorf("can't store the release: %w", err)
}
