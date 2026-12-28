package recipes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/registry"
)

// The image of a build: its tag, the builds of its platforms, and the index
// that names them.

// BuildingPrefix starts the tag that holds a platform's image while the
// others build, so that the registry's sweep keeps it.
const BuildingPrefix = "_building-"

const (
	// registryTimeout bounds one call of the registry.
	registryTimeout = time.Minute
	// maxAnswer is the most bytes read of one answer of the registry: the
	// largest manifest it takes.
	maxAnswer = 4 << 20
)

// plan returns the tag and the platforms of build.
func (b *Builds) plan(ctx context.Context, name string, build *pb.RecipeBuild) (tag string, platforms []string, err error) {
	if _, platforms, err = b.c.Repos.Resolve(ctx, name, build.GetCommit()); err != nil {
		return "", nil, err
	}
	if len(platforms) == 0 {
		arches, err := b.c.Arches()
		if err != nil {
			return "", nil, err
		}
		if len(arches) == 0 {
			return "", nil, errors.New("no node can build")
		}
		for _, arch := range arches {
			platforms = append(platforms, "linux/"+arch)
		}
	}
	tag, err = b.newTag(ctx, name, BaseTag(build.GetRef(), build.GetCommit()))
	return tag, platforms, err
}

// BaseTag is the tag that a build of commit, which ref named, takes if the
// recipe's images have none of its name: the git tag's name, or the start of
// the commit's hash.
func BaseTag(ref, commit string) string {
	if tag, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
		return tag
	}
	return commit[:min(len(commit), 7)]
}

// newTag returns the first of base, base-2, base-3, ... that no image of
// name has, so that there is always a new image to deploy.
func (b *Builds) newTag(ctx context.Context, name, base string) (string, error) {
	if ociregistry.CheckTag(base) != nil || strings.HasPrefix(base, BuildingPrefix) {
		return "", fmt.Errorf("the git tag %q can't name an image", base)
	}
	a, err := b.call(ctx, http.MethodGet, name, "tags/list", "", nil)
	if err != nil {
		return "", err
	}
	var list struct {
		Tags []string `json:"tags"`
	}
	switch a.status {
	case http.StatusNotFound: // no image yet
	case http.StatusOK:
		if err := json.Unmarshal(a.body, &list); err != nil {
			return "", fmt.Errorf("recipes: decode the tags of %s: %w", name, err)
		}
	default:
		return "", a.unexpected()
	}
	taken := map[string]bool{}
	for _, tag := range list.Tags {
		taken[tag] = true
	}
	tag := base
	for n := 2; taken[tag]; n++ {
		tag = fmt.Sprintf("%s-%d", base, n)
	}
	return tag, ociregistry.CheckTag(tag)
}

// descriptor names an image's manifest in an index.
type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int    `json:"size"`
	Platform  struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
	} `json:"platform"`
}

// build builds each platform, one after the other, and puts the index of
// their images under tag. The tags that held them meanwhile are deleted,
// whatever came of it.
func (b *Builds) build(name, tag string, platforms []string, build *Build) (err error) {
	var held []string
	defer func() {
		// The index is put, or never will be.
		ctx := context.WithoutCancel(b.ctx)
		for _, t := range held {
			if e := b.untag(ctx, name, t); e != nil {
				b.c.Log.Warn("recipes: a build's tag stays until the next build", "recipe", name, "tag", t, "err", e)
			}
		}
	}()
	images := make([]descriptor, 0, len(platforms))
	for _, platform := range platforms {
		arch := strings.TrimPrefix(platform, "linux/")
		commit := build.Record().GetCommit()
		src, err := b.c.Repos.Archive(build.ctx, name, commit)
		if err != nil {
			return err
		}
		building := BuildingPrefix + arch
		held = append(held, building)
		digest, err := b.c.Build(build.ctx, name, building, platform, src, build)
		if closeErr := src.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		image, err := b.describe(build.ctx, name, digest)
		if err != nil {
			return err
		}
		image.Platform.OS, image.Platform.Architecture = "linux", arch
		images = append(images, image)
	}
	index, err := json.Marshal(struct {
		SchemaVersion int          `json:"schemaVersion"`
		MediaType     string       `json:"mediaType"`
		Manifests     []descriptor `json:"manifests"`
	}{2, registry.OCIIndex, images})
	if err != nil {
		return err
	}
	a, err := b.call(build.ctx, http.MethodPut, name, "manifests/"+tag, registry.OCIIndex, index)
	if err != nil {
		return err
	}
	if a.status != http.StatusCreated {
		return a.unexpected()
	}
	return nil
}

// describe reads the manifest of name's image digest, as an index names it.
func (b *Builds) describe(ctx context.Context, name, digest string) (descriptor, error) {
	if err := ociregistry.CheckDigest(digest); err != nil {
		return descriptor{}, err
	}
	a, err := b.call(ctx, http.MethodGet, name, "manifests/"+digest, "", nil)
	if err != nil {
		return descriptor{}, err
	}
	if a.status != http.StatusOK {
		return descriptor{}, a.unexpected()
	}
	if got := fmt.Sprintf("sha256:%x", sha256.Sum256(a.body)); got != digest {
		return descriptor{}, fmt.Errorf("recipes: the manifest %s of %s reads as %s", digest, name, got)
	}
	return descriptor{MediaType: a.contentType, Digest: digest, Size: len(a.body)}, nil
}

// untag deletes a tag of name, which a build that failed may not have put.
func (b *Builds) untag(ctx context.Context, name, tag string) error {
	a, err := b.call(ctx, http.MethodDelete, name, "manifests/"+tag, "", nil)
	if err != nil {
		return err
	}
	if a.status != http.StatusAccepted && a.status != http.StatusNotFound {
		return a.unexpected()
	}
	return nil
}

// answer is the registry's answer to one call.
type answer struct {
	what        string // the call
	status      int
	contentType string
	body        []byte
}

func (a answer) unexpected() error {
	return fmt.Errorf("the registry answered %d to %s: %s", a.status, a.what, bytes.TrimSpace(a.body))
}

// call makes one call of the registry: method at rest of name's repository,
// with body, of contentType, if set.
func (b *Builds) call(ctx context.Context, method, name, rest, contentType string, body []byte) (answer, error) {
	ctx, cancel := context.WithTimeout(ctx, registryTimeout)
	defer cancel()
	what := method + " " + name + "/" + rest
	req, err := http.NewRequestWithContext(ctx, method, "https://"+registry.ClusterHost+"/v2/"+name+"/"+rest, bytes.NewReader(body))
	if err != nil {
		return answer{}, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", registry.AcceptManifests)
	resp, err := b.c.Registry.Do(req)
	if err != nil {
		return answer{}, fmt.Errorf("the registry can't be reached: %w", err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return answer{}, fmt.Errorf("recipes: read the registry's answer to %s: %w", what, err)
	}
	return answer{what: what, status: resp.StatusCode, contentType: resp.Header.Get("Content-Type"), body: got}, nil
}

// reason is why a build failed, in one line.
func reason(err error) string {
	why := err.Error()
	if e, ok := errors.AsType[*connect.Error](err); ok {
		why = e.Message()
	}
	line, _, _ := strings.Cut(why, "\n")
	return line
}
