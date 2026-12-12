package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
)

// Folders returns the folders image's configuration lists as its volumes,
// as a Dockerfile's VOLUME lines give them: each path cleaned, once, and
// sorted. A volume that isn't an absolute path is left out: it names no
// folder in the container. An image published for several platforms is read
// as built for the first its index lists: each is built from the same
// Dockerfile.
func (c *Client) Folders(ctx context.Context, image string) ([]string, error) {
	return readImage(ctx, c, image, "folders", foldersOf)
}

// foldersOf reads the folders of the image whose manifest tagOrDigest names
// in r.
func foldersOf(ctx context.Context, r repository, tagOrDigest string) ([]string, error) {
	body, index, err := r.manifest(ctx, tagOrDigest)
	if err != nil {
		return nil, err
	}
	if index {
		entries, err := indexEntries(body)
		if err != nil {
			return nil, err
		}
		first := entries[0].digest
		if err := checkDigest(first); err != nil {
			return nil, fmt.Errorf("the index's first image: %w", err)
		}
		if body, index, err = r.manifest(ctx, first); err != nil {
			return nil, err
		}
		if index {
			return nil, fmt.Errorf("the index's first image, %s, is an index itself", first)
		}
	}
	blob, err := r.config(ctx, body)
	if err != nil {
		return nil, err
	}
	var config struct {
		Config struct {
			Volumes map[string]struct{} `json:"Volumes"`
		} `json:"config"`
	}
	if err := json.Unmarshal(blob, &config); err != nil {
		return nil, fmt.Errorf("decoding the configuration blob: %w", err)
	}
	var folders []string
	for v := range config.Config.Volumes {
		if p := path.Clean(v); path.IsAbs(p) {
			folders = append(folders, p)
		}
	}
	slices.Sort(folders)
	return slices.Compact(folders), nil
}
