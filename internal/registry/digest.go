package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// Digest returns the digest of what image names in its registry now: of its
// index, or of its manifest if it is published for one platform. It asks with
// one HEAD request, so that the registry counts no download.
func (c *Client) Digest(ctx context.Context, image string) (string, error) {
	return readImage(ctx, c, image, "digest", digestOf)
}

// digestOf reads the digest of the manifest tagOrDigest names in r.
func digestOf(ctx context.Context, r repository, tagOrDigest string) (string, error) {
	resp, err := r.s.ask(ctx, http.MethodHead, r.base+"/manifests/"+tagOrDigest, AcceptManifests)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	digest := resp.Header.Get("Docker-Content-Digest")
	if digest == "" {
		return "", errors.New("the registry gave no Docker-Content-Digest")
	}
	if err := checkDigest(digest); err != nil {
		return "", fmt.Errorf("the Docker-Content-Digest: %w", err)
	}
	return digest, nil
}

// versionLabel is the label in which an image's maker says its version.
const versionLabel = "org.opencontainers.image.version"

// Version returns the version image's maker labelled it with
// (versionLabel); "" if they didn't. An image published for several
// platforms is read as built for the first its index lists.
func (c *Client) Version(ctx context.Context, image string) (string, error) {
	return readImage(ctx, c, image, "version", versionOf)
}

// versionOf reads the version label of the image whose manifest tagOrDigest
// names in r.
func versionOf(ctx context.Context, r repository, tagOrDigest string) (string, error) {
	blob, err := r.firstConfig(ctx, tagOrDigest)
	if err != nil {
		return "", err
	}
	var config struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"config"`
	}
	if err := json.Unmarshal(blob, &config); err != nil {
		return "", fmt.Errorf("decoding the configuration blob: %w", err)
	}
	return config.Config.Labels[versionLabel], nil
}
