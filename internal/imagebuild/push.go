package imagebuild

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sync"

	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/registry"
)

// maxAnswer is the most bytes read of the layout's index, or of an answer of
// the registry's, the largest of which is a manifest.
const maxAnswer = 4 << 20

// push puts the image of layout, a tar archive of an OCI layout, in the
// registry under req's name and tag, and returns its digest. Each blob is
// sent as it is read, and the tag is put once the whole archive was: a
// layout cut short names no image.
func (b *Builder) push(ctx context.Context, req Request, layout io.Reader) (digest string, err error) {
	var index []byte
	archive := tar.NewReader(layout)
	for {
		h, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("imagebuild: read the built image: %w", err)
		}
		switch dir, name := path.Split(h.Name); {
		case h.Typeflag != tar.TypeReg:
		case path.Base(dir) == "sha256":
			if err := b.pushBlob(ctx, req, "sha256:"+name, h.Size, archive); err != nil {
				return "", err
			}
		case name == "index.json":
			if index, err = io.ReadAll(io.LimitReader(archive, maxAnswer)); err != nil {
				return "", fmt.Errorf("imagebuild: read the built image's index: %w", err)
			}
		}
	}
	if _, err := io.Copy(io.Discard, layout); err != nil {
		return "", fmt.Errorf("imagebuild: read the built image: %w", err)
	}

	var images struct {
		Manifests []struct {
			MediaType string `json:"mediaType"`
			Digest    string `json:"digest"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(index, &images); err != nil {
		return "", fmt.Errorf("imagebuild: decode the built image's index: %w", err)
	}
	if n := len(images.Manifests); n != 1 {
		return "", fmt.Errorf("imagebuild: the build wrote %d images, not 1", n)
	}
	image := images.Manifests[0]
	// The build wrote the index: its digest goes in a URL's path below.
	if err := ociregistry.CheckDigest(image.Digest); err != nil {
		return "", fmt.Errorf("imagebuild: the built image's index: %w", err)
	}
	// The layout keeps the manifest among its blobs, and so it was sent.
	get, err := http.NewRequestWithContext(ctx, http.MethodGet, req.url("blobs/"+image.Digest, nil), nil)
	if err != nil {
		return "", fmt.Errorf("imagebuild: %w", err)
	}
	manifest, err := b.call(get, http.StatusOK)
	if err != nil {
		return "", err
	}
	if got := fmt.Sprintf("sha256:%x", sha256.Sum256(manifest)); got != image.Digest {
		return "", fmt.Errorf("imagebuild: the built image's manifest is %s as read, not %s: it is over %d bytes, or changed", got, image.Digest, maxAnswer)
	}
	put, err := http.NewRequestWithContext(ctx, http.MethodPut, req.url("manifests/"+req.Tag, nil), bytes.NewReader(manifest))
	if err != nil {
		return "", fmt.Errorf("imagebuild: %w", err)
	}
	put.Header.Set("Content-Type", image.MediaType)
	if _, err := b.call(put, http.StatusCreated); err != nil {
		return "", err
	}
	return image.Digest, nil
}

// pushBlob sends the blob digest, the next size bytes of r, which it leaves
// at their end.
func (b *Builder) pushBlob(ctx context.Context, req Request, digest string, size int64, r io.Reader) error {
	if err := ociregistry.CheckDigest(digest); err != nil {
		return fmt.Errorf("imagebuild: a blob of the built image: %w", err)
	}
	body := &closeNoted{Reader: r, closed: make(chan struct{})}
	post, err := http.NewRequestWithContext(ctx, http.MethodPost, req.url("blobs/uploads/", url.Values{"digest": {digest}}), body)
	if err != nil {
		return fmt.Errorf("imagebuild: %w", err)
	}
	post.ContentLength = size
	if _, err := b.call(post, http.StatusCreated); err != nil {
		return err
	}
	// The client may read the body still, once the registry has answered:
	// until it closes it, r is not ours to read on.
	<-body.closed
	return nil
}

// closeNoted is a request's body whose closed is closed as it is.
type closeNoted struct {
	io.Reader
	once   sync.Once
	closed chan struct{}
}

func (c *closeNoted) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

// url is the registry's URL of rest in r's repository.
func (r Request) url(rest string, query url.Values) string {
	u := url.URL{Scheme: "https", Host: registry.ClusterHost, Path: "/v2/" + r.Repository + "/" + rest, RawQuery: query.Encode()}
	return u.String()
}

// call sends req to the registry, and returns what it answers. Any status
// but want is an error, with the answer.
func (b *Builder) call(req *http.Request, want int) ([]byte, error) {
	resp, err := b.registry.Do(req)
	if err != nil {
		return nil, fmt.Errorf("imagebuild: put the image in the registry: %w", err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return nil, fmt.Errorf("imagebuild: read the registry's answer: %w", err)
	}
	if resp.StatusCode != want {
		return nil, fmt.Errorf("imagebuild: the registry answered %s: %s", resp.Status, bytes.TrimSpace(answer))
	}
	return answer, nil
}
