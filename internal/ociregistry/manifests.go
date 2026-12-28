package ociregistry

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/szatmary/homestead/internal/registry"
)

// maxManifest is the largest manifest taken, the size the OCI distribution
// spec asks every registry to take.
const maxManifest = 4 << 20

// tagPattern is the distribution spec's grammar of a tag.
var tagPattern = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)

// CheckTag returns an error unless tag is a tag, by the distribution
// spec's grammar.
func CheckTag(tag string) error {
	if !tagPattern.MatchString(tag) {
		return fmt.Errorf("%q isn't a tag", tag)
	}
	return nil
}

// parseReference reads the reference of a manifest: a digest when it holds
// ":", or else a tag.
func parseReference(ref string) (tag string, d digest, err error) {
	if strings.Contains(ref, ":") {
		d, err = parseDigest(ref)
		return "", d, err
	}
	if err := CheckTag(ref); err != nil {
		// The OCI distribution spec has no code for a bad tag; this is the
		// nearest one clients know.
		return "", "", fail(http.StatusBadRequest, codeManifestInvalid, "%v", err)
	}
	return ref, "", nil
}

func manifestUnknown(repo repository, ref string) error {
	return fail(http.StatusNotFound, codeManifestUnknown, "%s has no manifest %s", repo.name, ref)
}

// putManifest answers PUT of a manifest, by tag or by digest. Every blob and
// manifest it names must be present.
func (s *Server) putManifest(w http.ResponseWriter, r *http.Request, repo repository, ref string) error {
	tag, want, err := parseReference(ref)
	if err != nil {
		return err
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return fail(http.StatusBadRequest, codeManifestInvalid, "the Content-Type %q isn't a media type", r.Header.Get("Content-Type"))
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxManifest+1))
	if err != nil {
		return fmt.Errorf("reading the manifest: %w", err)
	}
	if len(body) > maxManifest {
		return fail(http.StatusRequestEntityTooLarge, codeSizeInvalid, "the manifest is larger than %d bytes", maxManifest)
	}
	d := digestOf(body)
	if want != "" && d != want {
		return fail(http.StatusBadRequest, codeDigestInvalid, "the manifest's digest is %s, not %s", d, want)
	}
	refs, err := referencesOf(mediaType, body)
	if err != nil {
		return err
	}

	s.named.RLock()
	defer s.named.RUnlock()
	for _, b := range refs.blobs {
		if err := s.mustBePresent(blobFile(b), b); err != nil {
			return err
		}
	}
	// A manifest an index names must be this repository's: its link, which
	// never outlives its bytes.
	for _, m := range refs.manifests {
		if err := s.mustBePresent(repo.manifestLink(m), m); err != nil {
			return err
		}
	}
	// The bytes go first and the tag last, so no tag or link ever names a
	// manifest that isn't all there.
	if err := s.writeFile(blobFile(d), body); err != nil {
		return err
	}
	if err := s.writeFile(repo.manifestLink(d), []byte(mediaType)); err != nil {
		return err
	}
	if tag != "" {
		if err := s.writeFile(repo.tagFile(tag), []byte(d)); err != nil {
			return err
		}
	}
	created(w, repo.apiPath("manifests/"+string(d)), d)
	return nil
}

// mustBePresent answers MANIFEST_BLOB_UNKNOWN when the file name of d, which
// a manifest names, is absent.
func (s *Server) mustBePresent(name string, d digest) error {
	_, err := s.files.Stat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return fail(http.StatusBadRequest, codeManifestBlobUnknown, "the manifest names %s, which isn't here", d)
	}
	return err
}

// digestOf is the digest of b.
func digestOf(b []byte) digest {
	sum := sha256.Sum256(b)
	return sumDigest(sum[:])
}

// references is what a manifest names: an image's blobs, its configuration
// and layers, or the manifests an index lists.
type references struct {
	blobs     []digest
	manifests []digest
}

// referencesOf reads what the manifest body, of mediaType, names.
func referencesOf(mediaType string, body []byte) (references, error) {
	var refs references
	switch mediaType {
	case registry.OCIIndex, registry.DockerManifestList:
		var index struct {
			Manifests []struct {
				Digest string `json:"digest"`
			} `json:"manifests"`
		}
		if err := json.Unmarshal(body, &index); err != nil {
			return refs, fail(http.StatusBadRequest, codeManifestInvalid, "decoding the index: %v", err)
		}
		for _, m := range index.Manifests {
			d, err := namedDigest(m.Digest)
			if err != nil {
				return refs, err
			}
			refs.manifests = append(refs.manifests, d)
		}
	case registry.OCIManifest, registry.DockerManifest:
		var image struct {
			Config struct {
				Digest string `json:"digest"`
			} `json:"config"`
			Layers []struct {
				Digest string `json:"digest"`
			} `json:"layers"`
		}
		if err := json.Unmarshal(body, &image); err != nil {
			return refs, fail(http.StatusBadRequest, codeManifestInvalid, "decoding the manifest: %v", err)
		}
		named := []string{image.Config.Digest}
		for _, l := range image.Layers {
			named = append(named, l.Digest)
		}
		for _, n := range named {
			d, err := namedDigest(n)
			if err != nil {
				return refs, err
			}
			refs.blobs = append(refs.blobs, d)
		}
	default:
		return refs, fail(http.StatusBadRequest, codeManifestInvalid, "%q isn't the media type of a manifest or an index", mediaType)
	}
	return refs, nil
}

// namedDigest checks a digest a manifest names.
func namedDigest(s string) (digest, error) {
	if !digestPattern.MatchString(s) {
		return "", fail(http.StatusBadRequest, codeManifestInvalid, "the manifest names %q, which isn't a sha256 digest", s)
	}
	return digest(s), nil
}

// getManifest answers GET and HEAD of a manifest, by tag or by digest, with
// the media type it was put with; and by tag, with when the tag was last put,
// as Last-Modified. It answers no call by that time: two puts in one second
// share it.
func (s *Server) getManifest(w http.ResponseWriter, r *http.Request, repo repository, ref string) error {
	d, err := s.manifestDigest(repo, ref)
	if err != nil {
		return err
	}
	mediaType, err := s.readFile(repo.manifestLink(d))
	if errors.Is(err, fs.ErrNotExist) {
		return manifestUnknown(repo, ref)
	}
	if err != nil {
		return err
	}
	body, err := s.readFile(blobFile(d))
	if errors.Is(err, fs.ErrNotExist) {
		// The sweep deleted the manifest since its link was read.
		return manifestUnknown(repo, ref)
	}
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", string(mediaType))
	w.Header().Set("Docker-Content-Digest", string(d))
	if ref != string(d) {
		info, err := s.files.Stat(repo.tagFile(ref))
		if errors.Is(err, fs.ErrNotExist) {
			// The tag was deleted since it was read.
			return manifestUnknown(repo, ref)
		}
		if err != nil {
			return err
		}
		w.Header().Set("Last-Modified", info.ModTime().UTC().Format(http.TimeFormat))
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	return nil
}

// manifestDigest is the digest of the manifest ref names in repo: ref itself,
// or what the tag ref names.
func (s *Server) manifestDigest(repo repository, ref string) (digest, error) {
	tag, d, err := parseReference(ref)
	if err != nil || tag == "" {
		return d, err
	}
	return s.tagDigest(repo, tag)
}

// tagDigest is the digest tag names in repo.
func (s *Server) tagDigest(repo repository, tag string) (digest, error) {
	b, err := s.readFile(repo.tagFile(tag))
	if errors.Is(err, fs.ErrNotExist) {
		return "", manifestUnknown(repo, tag)
	}
	if err != nil {
		return "", err
	}
	if !digestPattern.Match(b) {
		return "", fmt.Errorf("the tag %s of %s holds %q, not a digest", tag, repo.name, b)
	}
	return digest(b), nil
}

// deleteManifest answers DELETE of a manifest. By tag, it deletes the tag
// alone. By digest, it deletes the manifest from the repository, and every
// tag that names it. What then names nothing is the sweep's to delete.
func (s *Server) deleteManifest(w http.ResponseWriter, _ *http.Request, repo repository, ref string) error {
	tag, d, err := parseReference(ref)
	if err != nil {
		return err
	}
	s.named.RLock()
	defer s.named.RUnlock()
	if tag != "" {
		err = s.files.Remove(repo.tagFile(tag))
		if errors.Is(err, fs.ErrNotExist) {
			return manifestUnknown(repo, ref)
		}
	} else {
		err = s.deleteByDigest(repo, d)
	}
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusAccepted)
	return nil
}

// deleteByDigest deletes the manifest d from repo, its tags first.
func (s *Server) deleteByDigest(repo repository, d digest) error {
	_, err := s.files.Stat(repo.manifestLink(d))
	if errors.Is(err, fs.ErrNotExist) {
		return manifestUnknown(repo, string(d))
	}
	if err != nil {
		return err
	}
	tags, err := s.tags(repo)
	if err != nil {
		return err
	}
	for _, tag := range tags {
		named, err := s.tagDigest(repo, tag)
		if err != nil {
			return err
		}
		if named != d {
			continue
		}
		if err := s.files.Remove(repo.tagFile(tag)); err != nil {
			return err
		}
	}
	return s.files.Remove(repo.manifestLink(d))
}

// tagList is the protocol's answer to GET of a repository's tags.
type tagList struct {
	Name string   `json:"name"`
	Tags []string `json:"tags"`
}

// listTags answers GET of a repository's tags.
func (s *Server) listTags(w http.ResponseWriter, _ *http.Request, repo repository, _ string) error {
	_, err := s.files.Stat(repo.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return fail(http.StatusNotFound, codeNameUnknown, "no repository %s", repo.name)
	}
	if err != nil {
		return err
	}
	tags, err := s.tags(repo)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, tagList{repo.name, tags})
	return nil
}

// tags lists the tags of repo, in order. A file of their folder that isn't a
// tag is a temporary file: a tag being written, or one a failure left.
func (s *Server) tags(repo repository) ([]string, error) {
	names, err := s.readDirNames(repo.tagsDir())
	if err != nil {
		return nil, err
	}
	tags := []string{}
	for _, n := range names {
		if tagPattern.MatchString(n) {
			tags = append(tags, n)
		}
	}
	slices.Sort(tags)
	return tags, nil
}

// catalog answers GET of the repositories.
func (s *Server) catalog(w http.ResponseWriter) error {
	repos, err := s.repositories()
	if err != nil {
		return err
	}
	names := []string{}
	for _, r := range repos {
		names = append(names, r.name)
	}
	slices.Sort(names)
	writeJSON(w, http.StatusOK, struct {
		Repositories []string `json:"repositories"`
	}{names})
	return nil
}

// repositories lists the repositories in the folder. Their folders' names
// were made only from checked names.
func (s *Server) repositories() ([]repository, error) {
	names, err := s.readDirNames(repositoriesDir)
	if err != nil {
		return nil, err
	}
	repos := make([]repository, len(names))
	for i, n := range names {
		repos[i] = repository{name: strings.ReplaceAll(n, "+", "/"), dir: repositoriesDir + "/" + n}
	}
	return repos, nil
}
