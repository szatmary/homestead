package ociregistry

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"
)

// Pinned is an image that a sweep keeps, though no tag names it: one a
// container runs by its digest, can go back to, or downloads for an update.
type Pinned struct {
	Repository string // as CheckName takes it
	Digest     string // of its manifest or index, as CheckDigest takes it
}

// Sweep deletes the uploads UploadGrace after their last write, and, once
// nothing has been written for BlobGrace (recent), what nothing names:
//   - the manifests that neither a tag nor pinned reaches, and the blobs no
//     kept manifest names;
//   - the repositories left with neither tags nor manifests;
//   - the temporary files a failure left.
func (s *Server) Sweep(ctx context.Context, pinned []Pinned) error {
	s.named.Lock()
	defer s.named.Unlock()
	w := &sweeping{s: s, ctx: ctx, now: s.clock.Now(), blobs: map[digest]bool{}}
	recent, err := w.recent()
	if err != nil {
		return fmt.Errorf("sweeping the registry: %w", err)
	}
	blobs := 0
	if !recent {
		if blobs, err = w.sweepUnnamed(pinned); err != nil {
			return err
		}
	}
	uploads, err := w.deleteFiles(uploadsDir, func(e fs.DirEntry) (bool, error) {
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return true, nil // cancelled since it was listed: nothing to delete
		}
		if err != nil {
			return false, err
		}
		return !w.expired(info, UploadGrace), nil
	})
	if err != nil {
		return fmt.Errorf("sweeping the registry's uploads: %w", err)
	}
	if blobs+uploads+w.manifests+w.repositories > 0 {
		s.log.Info("registry swept", "blobs", blobs, "manifests", w.manifests, "uploads", uploads, "repositories", w.repositories)
	}
	return nil
}

// sweeping is one run of Sweep.
type sweeping struct {
	s   *Server
	ctx context.Context
	// now is the one time the run ages every file by.
	now time.Time
	// blobs are the blobs a kept manifest names, of every repository.
	blobs map[digest]bool
	// manifests and repositories count what the run deleted.
	manifests, repositories int
}

// recent reports whether an upload or a blob was written within BlobGrace:
// a push may be under way (BlobGrace). A manifest's put writes its bytes,
// a blob, before its link and its tag, so these are never younger than the
// newest blob but by the moment between. Nothing writes a blob or a
// manifest while the sweep runs (named), so what it finds of them holds to
// its end.
func (w *sweeping) recent() (bool, error) {
	for _, dir := range []string{uploadsDir, blobsDir} {
		entries, err := w.s.files.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		for _, e := range entries {
			info, err := e.Info()
			if errors.Is(err, fs.ErrNotExist) {
				continue // an upload cancelled since it was listed
			}
			if err != nil {
				return false, err
			}
			if !w.expired(info, BlobGrace) {
				return true, nil
			}
		}
	}
	return false, nil
}

// sweepUnnamed deletes what nothing names, as Sweep says, and returns how
// many blobs it deleted.
func (w *sweeping) sweepUnnamed(pinned []Pinned) (int, error) {
	repos, err := w.s.repositories()
	if err != nil {
		return 0, err
	}
	// Every repository is marked before anything is deleted, as any of them
	// may name a blob.
	kept := make([]map[digest]bool, len(repos))
	for i, repo := range repos {
		if err := w.ctx.Err(); err != nil {
			return 0, err
		}
		if kept[i], err = w.mark(repo, pinned); err != nil {
			return 0, fmt.Errorf("sweeping the registry: %s: %w", repo.name, err)
		}
	}
	// Each repository's manifests go before the blobs: a manifest's link
	// never outlives its bytes.
	for i, repo := range repos {
		if err := w.sweepRepository(repo, kept[i]); err != nil {
			return 0, fmt.Errorf("sweeping the registry: %s: %w", repo.name, err)
		}
	}
	blobs, err := w.deleteFiles(blobsDir, func(e fs.DirEntry) (bool, error) {
		d, ok := digestOfHex(e.Name())
		return ok && w.blobs[d], nil
	})
	if err != nil {
		return blobs, fmt.Errorf("sweeping the registry's blobs: %w", err)
	}
	return blobs, nil
}

// mark returns the manifests of repo that are kept, those a tag or an image
// of pinned reaches, with the manifests they name, and marks the blobs they
// name, their own bytes too.
func (w *sweeping) mark(repo repository, pinned []Pinned) (map[digest]bool, error) {
	tags, err := w.s.tags(repo)
	if err != nil {
		return nil, err
	}
	kept := map[digest]bool{}
	var keep func(d digest, mayBeGone bool) error
	keep = func(d digest, mayBeGone bool) error {
		if kept[d] {
			return nil
		}
		mediaType, err := w.s.readFile(repo.manifestLink(d))
		if errors.Is(err, fs.ErrNotExist) && mayBeGone {
			// An index may name a manifest since deleted by its digest, and
			// so may a container: nothing of it is left to keep. A tag's
			// manifest goes only after the tag.
			return nil
		}
		if err != nil {
			return fmt.Errorf("the manifest %s: %w", d, err)
		}
		body, err := w.s.readFile(blobFile(d))
		if err != nil {
			return fmt.Errorf("the manifest %s: %w", d, err)
		}
		kept[d] = true
		w.blobs[d] = true
		refs, err := referencesOf(string(mediaType), body)
		if err != nil {
			return fmt.Errorf("the manifest %s: %w", d, err)
		}
		for _, b := range refs.blobs {
			w.blobs[b] = true
		}
		for _, m := range refs.manifests {
			if err := keep(m, true); err != nil {
				return err
			}
		}
		return nil
	}
	for _, tag := range tags {
		d, err := w.s.tagDigest(repo, tag)
		if err != nil {
			return nil, err
		}
		if err := keep(d, false); err != nil {
			return nil, err
		}
	}
	for _, p := range pinned {
		if p.Repository != repo.name {
			continue
		}
		d, err := parseDigest(p.Digest)
		if err != nil {
			return nil, fmt.Errorf("a pinned image: %w", err)
		}
		if err := keep(d, true); err != nil {
			return nil, err
		}
	}
	return kept, nil
}

// sweepRepository deletes the manifests of repo that aren't kept, and the
// temporary files among its tags, then repo itself when it is left with
// neither tags nor manifests.
func (w *sweeping) sweepRepository(repo repository, kept map[digest]bool) error {
	n, err := w.deleteFiles(repo.manifestsDir(), func(e fs.DirEntry) (bool, error) {
		d, ok := digestOfHex(e.Name())
		return ok && kept[d], nil
	})
	w.manifests += n
	if err != nil {
		return err
	}
	if _, err := w.deleteFiles(repo.tagsDir(), func(e fs.DirEntry) (bool, error) {
		return tagPattern.MatchString(e.Name()), nil
	}); err != nil {
		return err
	}
	for _, dir := range []string{repo.tagsDir(), repo.manifestsDir()} {
		names, err := w.s.readDirNames(dir)
		if err != nil {
			return err
		}
		if len(names) > 0 {
			return nil
		}
	}
	// A repository pushed to by digest alone has no tags folder.
	for _, dir := range []string{repo.tagsDir(), repo.manifestsDir(), repo.dir + "/manifests", repo.dir} {
		if err := w.s.files.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	w.repositories++
	return nil
}

// deleteFiles deletes the files of the folder dir that keep doesn't keep,
// and returns how many.
func (w *sweeping) deleteFiles(dir string, keep func(fs.DirEntry) (bool, error)) (int, error) {
	entries, err := w.s.files.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	deleted := 0
	for _, e := range entries {
		if err := w.ctx.Err(); err != nil {
			return deleted, err
		}
		kept, err := keep(e)
		if err != nil {
			return deleted, err
		}
		if kept {
			continue
		}
		err = w.s.files.Remove(dir + "/" + e.Name())
		// Only an upload may go while the sweep runs, finished or cancelled:
		// every other change waits for it.
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
}

// expired is whether the file info describes was last written more than
// grace before the run's time.
func (w *sweeping) expired(info fs.FileInfo, grace time.Duration) bool {
	return w.now.Sub(info.ModTime()) > grace
}
