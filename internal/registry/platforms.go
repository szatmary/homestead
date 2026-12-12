package registry

import (
	"context"
	"encoding/json"
	"fmt"
)

// Platform is one build of an image: an operating system, a CPU type and,
// where the image names one, a variant such as "v7".
type Platform struct{ OS, Arch, Variant string }

// Platforms returns the platforms image is published for. It authenticates
// anonymously when the registry asks for a bearer token. Attestation entries
// (platform unknown/unknown) are left out.
func (c *Client) Platforms(ctx context.Context, image string) ([]Platform, error) {
	return readImage(ctx, c, image, "platforms", platformsOf)
}

// platformsOf reads the platforms of the image whose manifest tagOrDigest
// names in r: those its index lists, or the one its configuration names.
func platformsOf(ctx context.Context, r repository, tagOrDigest string) ([]Platform, error) {
	body, index, err := r.manifest(ctx, tagOrDigest)
	if err != nil {
		return nil, err
	}
	if index {
		entries, err := indexEntries(body)
		if err != nil {
			return nil, err
		}
		platforms := make([]Platform, len(entries))
		for i, e := range entries {
			platforms[i] = e.platform
		}
		return platforms, nil
	}
	blob, err := r.config(ctx, body)
	if err != nil {
		return nil, err
	}
	var config struct {
		OS      string `json:"os"`
		Arch    string `json:"architecture"`
		Variant string `json:"variant"`
	}
	if err := json.Unmarshal(blob, &config); err != nil {
		return nil, fmt.Errorf("decoding the configuration blob: %w", err)
	}
	if config.OS == "" || config.Arch == "" {
		return nil, fmt.Errorf("the configuration blob names no os and architecture")
	}
	return []Platform{{config.OS, config.Arch, config.Variant}}, nil
}
