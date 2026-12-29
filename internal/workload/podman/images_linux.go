package podman

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/workload"
)

// ownImages starts the name of each image Homestead makes on the node: the
// device placeholder's (devices.HoldImage) and the services', whose old ones
// the services' supervisor removes.
const ownImages = "localhost/homestead-"

// image is an image as `podman image ls --format json` gives it.
type image struct {
	ID          string `json:"Id"`
	Names       []string
	RepoDigests []string // a registry's name and a digest, of the image and of the index it was pulled by
	Size        int64
	Created     int64 // Unix seconds
	Containers  int   // made from it, whatever state they are in
}

// images returns every image of the account's Podman, less the layers in
// between that it leaves out: none without Podman, which the Doctor's check
// says.
func (e *engine) images(ctx context.Context) ([]image, error) {
	return podmanList[image](ctx, e, "list the images", "image", "ls")
}

// podmanList runs a podman command that lists something, args, and returns
// its answer in JSON: none without Podman. doing starts its error.
func podmanList[T any](ctx context.Context, e *engine, doing string, args ...string) ([]T, error) {
	out, err := e.run(ctx, nil, e.podmanPath, append(args, "--format", "json")...)
	if errors.Is(err, exec.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %s", doing, lastLine(out, err))
	}
	// Podman may write warnings before its answer, a line each.
	start := 0
	if !bytes.HasPrefix(out, []byte("[")) {
		start = bytes.Index(out, []byte("\n[")) + 1
	}
	var list []T
	// A decoder reads no further than the answer.
	if err := json.NewDecoder(bytes.NewReader(out[start:])).Decode(&list); err != nil {
		return nil, fmt.Errorf("%s: podman's answer: %w", doing, err)
	}
	return list, nil
}

// container is a container as `podman ps --format json` gives it.
type container struct {
	Names   []string
	ImageID string
}

// PullImage asks Podman whether it has the image first: podman pull would ask
// the registry again for one it has by its tag.
func (e *engine) PullImage(ctx context.Context, image string) error {
	out, err := e.run(ctx, nil, e.podmanPath, "image", "exists", image)
	if err == nil {
		return nil
	}
	// Status 1 says that Podman hasn't the image.
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 1 {
		return endOf(ctx, errors.New(lastLine(out, err)))
	}
	return endOf(ctx, e.podman(ctx, "pull", image))
}

// ImageDigests reads the containers before the images: Podman keeps the image
// of a container that exists.
func (e *engine) ImageDigests(ctx context.Context) (map[string][]string, error) {
	containers, err := podmanList[container](ctx, e, "list the containers", "ps", "--all")
	if err != nil {
		return nil, err
	}
	all, err := e.images(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string][]string, len(all))
	for _, i := range all {
		byID[i.ID] = i.digests()
	}
	digests := map[string][]string{}
	for _, c := range containers {
		for _, n := range c.Names {
			if name, ok := strings.CutPrefix(n, containerPrefix); ok {
				digests[name] = byID[c.ImageID]
			}
		}
	}
	return digests, nil
}

// digests returns the digests of RepoDigests, each once, in its order.
func (i image) digests() []string {
	var digests []string
	for _, name := range i.RepoDigests {
		if _, digest, ok := strings.Cut(name, "@"); ok && !slices.Contains(digests, digest) {
			digests = append(digests, digest)
		}
	}
	return digests
}

// old says whether nothing uses i: keep holds the canonical references
// (registry.Canonical) of the images that are used.
func (i image) old(keep map[string]bool) bool {
	return i.Containers == 0 && !slices.ContainsFunc(slices.Concat(i.Names, i.RepoDigests), func(name string) bool {
		if strings.HasPrefix(name, ownImages) {
			return true
		}
		// A name that is no fully qualified reference is one that no
		// container's file can hold.
		ref, err := registry.Canonical(name)
		return err == nil && keep[ref]
	})
}

func canonicalSet(images []string) (map[string]bool, error) {
	set := map[string]bool{}
	for _, name := range images {
		ref, err := registry.Canonical(name)
		if err != nil {
			return nil, err
		}
		set[ref] = true
	}
	return set, nil
}

func (e *engine) OldImages(ctx context.Context, keep []string) ([]workload.OldImage, error) {
	kept, err := canonicalSet(keep)
	if err != nil {
		return nil, err
	}
	all, err := e.images(ctx)
	if err != nil {
		return nil, err
	}
	var old []workload.OldImage
	for _, i := range all {
		if i.old(kept) {
			old = append(old, workload.OldImage{ID: i.ID, Names: i.Names, Size: i.Size, Created: time.Unix(i.Created, 0)})
		}
	}
	slices.SortFunc(old, func(a, b workload.OldImage) int {
		return cmp.Or(cmp.Compare(b.Size, a.Size), cmp.Compare(a.ID, b.ID))
	})
	return old, nil
}

func (e *engine) RemoveOldImages(ctx context.Context, keep, ids []string) (notFound []string, err error) {
	kept, err := canonicalSet(keep)
	if err != nil {
		return nil, err
	}
	all, err := e.images(ctx)
	if err != nil {
		return nil, err
	}
	var remove []image
	for n, id := range ids {
		if slices.Contains(ids[:n], id) {
			continue
		}
		at := slices.IndexFunc(all, func(i image) bool { return i.ID == id })
		switch {
		case at < 0:
			notFound = append(notFound, id)
		case !all[at].old(kept):
			return nil, fmt.Errorf("%w: %s", workload.ErrImageUsed, all[at].label())
		default:
			remove = append(remove, all[at])
		}
	}
	// A podman killed as it deletes may leave its storage half changed.
	ctx = context.WithoutCancel(ctx)
	for _, i := range remove {
		// By its names, as Podman deletes an image of many by its ID only if
		// forced, which would delete the containers made from it since too.
		args := i.Names
		if len(args) == 0 {
			args = []string{i.ID}
		}
		if err := e.podman(ctx, append([]string{"image", "rm"}, args...)...); err != nil {
			return nil, errors.New(i.label() + ": " + err.Error())
		}
	}
	return notFound, nil
}

// label names i in an error.
func (i image) label() string {
	if len(i.Names) > 0 {
		return i.Names[0]
	}
	return i.ID[:min(12, len(i.ID))]
}
