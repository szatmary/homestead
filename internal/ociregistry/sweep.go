package ociregistry

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"
)

// Sweep deletes what nothing names:
//   - the manifests no tag reaches and the blobs no kept manifest names, once
//     BlobGrace has passed since they were written. A manifest younger than
//     that is kept with what it names: a push under way puts an index's
//     manifests before the index that names them. No blob goes while an
//     upload was written within BlobGrace (uploadRecent).
//   - the uploads UploadGrace after their last write;
//   - the repositories left with neither tags nor manifests;
//   - the temporary files a failure left, with the grace of their folder.
func (s *Server) Sweep(ctx context.Context) error {
	s.named.Lock()
	defer s.named.Unlock()
	w := &sweeping{s: s, ctx: ctx, now: s.clock.Now(), blobs: map[digest]bool{}}
	pushing, err := w.uploadRecent()
	if err != nil {
		return fmt.Errorf("sweeping the registry's uploads: %w", err)
	}
	repos, err := s.repositories()
	if err != nil {
		return err
	}
	// Every repository is marked before anything is deleted, as any of them
	// may name a blob.
	kept := make([]map[digest]bool, len(repos))
	for i, repo := range repos {
		if err := ctx.Err(); err != nil {
			return err
		}
		if kept[i], err = w.mark(repo); err != nil {
			return fmt.Errorf("sweeping the registry: %s: %w", repo.name, err)
		}
	}
	// Each repository's manifests go before the blobs: a manifest's link
	// never outlives its bytes.
	for i, repo := range repos {
		if err := w.sweepRepository(repo, kept[i]); err != nil {
			return fmt.Errorf("sweeping the registry: %s: %w", repo.name, err)
		}
	}
	blobs := 0
	if !pushing {
		blobs, err = w.deleteExpired(blobsDir, BlobGrace, func(name string) bool {
			d, ok := digestOfHex(name)
			return ok && w.blobs[d]
		})
		if err != nil {
			return fmt.Errorf("sweeping the registry's blobs: %w", err)
		}
	}
	uploads, err := w.deleteExpired(uploadsDir, UploadGrace, func(string) bool { return false })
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
	// now is the one time the run ages every file by, so a manifest kept as
	// young is never deleted as old in the same run.
	now time.Time
	// blobs are the blobs a kept manifest names, of every repository.
	blobs map[digest]bool
	// manifests and repositories count what the run deleted.
	manifests, repositories int
}

// uploadRecent reports whether an upload was written within BlobGrace: a
// push may be under way, whose blobs that finished long before its last
// one are old, and named by no manifest yet (BlobGrace).
func (w *sweeping) uploadRecent() (bool, error) {
	entries, err := w.s.files.ReadDir(uploadsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue // cancelled since it was listed
		}
		if err != nil {
			return false, err
		}
		if !w.expired(info, BlobGrace) {
			return true, nil
		}
	}
	return false, nil
}

// mark returns the manifests of repo that are kept, those a tag reaches and
// those younger than BlobGrace, with the manifests they name, and marks the
// blobs they name, their own bytes too.
func (w *sweeping) mark(repo repository) (map[digest]bool, error) {
	var roots []digest
	tags, err := w.s.tags(repo)
	if err != nil {
		return nil, err
	}
	for _, tag := range tags {
		d, err := w.s.tagDigest(repo, tag)
		if err != nil {
			return nil, err
		}
		roots = append(roots, d)
	}
	links, err := w.s.files.ReadDir(repo.manifestsDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, l := range links {
		d, ok := digestOfHex(l.Name())
		if !ok {
			continue // a temporary file
		}
		info, err := l.Info()
		if err != nil {
			return nil, err
		}
		if !w.expired(info, BlobGrace) {
			roots = append(roots, d)
		}
	}

	kept := map[digest]bool{}
	var keep func(d digest, child bool) error
	keep = func(d digest, child bool) error {
		if kept[d] {
			return nil
		}
		mediaType, err := w.s.readFile(repo.manifestLink(d))
		if errors.Is(err, fs.ErrNotExist) && child {
			// An index may name a manifest since deleted by its digest:
			// nothing of it is left to keep. A tag's manifest goes only
			// after the tag, and a young manifest was just listed.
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
	for _, d := range roots {
		if err := keep(d, false); err != nil {
			return nil, err
		}
	}
	return kept, nil
}

// sweepRepository deletes the manifests of repo that aren't kept, and the
// temporary files among its tags, once BlobGrace has passed, then repo itself
// when it is left with neither tags nor manifests.
func (w *sweeping) sweepRepository(repo repository, kept map[digest]bool) error {
	n, err := w.deleteExpired(repo.manifestsDir(), BlobGrace, func(name string) bool {
		d, ok := digestOfHex(name)
		return ok && kept[d]
	})
	w.manifests += n
	if err != nil {
		return err
	}
	if _, err := w.deleteExpired(repo.tagsDir(), BlobGrace, tagPattern.MatchString); err != nil {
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

// deleteExpired deletes the files of the folder dir that keep doesn't keep
// and that were last written more than grace ago, and returns how many.
func (w *sweeping) deleteExpired(dir string, grace time.Duration, keep func(name string) bool) (int, error) {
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
		if keep(e.Name()) {
			continue
		}
		// Only an upload may go while the sweep runs, finished or cancelled:
		// every other change waits for it.
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return deleted, err
		}
		if !w.expired(info, grace) {
			continue
		}
		err = w.s.files.Remove(dir + "/" + e.Name())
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
