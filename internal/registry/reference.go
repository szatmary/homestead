package registry

import (
	"fmt"
	"strings"
)

// dockerHubAPIHost is where Docker Hub serves the registry API; the name
// docker.io only names the registry.
const dockerHubAPIHost = "registry-1.docker.io"

// reference is an image name split into the parts a registry request needs.
type reference struct {
	// apiHost is the host to send requests to.
	apiHost string
	// repository is the path of the image on that host.
	repository string
	// tagOrDigest is what to ask the manifests endpoint for.
	tagOrDigest string
}

// Host returns the registry host of image as written, for error messages.
func Host(image string) string {
	host, _, _ := strings.Cut(image, "/")
	return host
}

// parseReference splits a fully qualified image name into a registry
// reference. The registry host is required; a name without a tag asks for
// "latest", the same tag the container engine runs.
func parseReference(image string) (reference, error) {
	host, path, ok := strings.Cut(image, "/")
	if !ok || path == "" || !looksLikeHost(host) {
		return reference{}, fmt.Errorf("image %q has no registry host and repository", image)
	}
	ref := reference{apiHost: host, repository: path, tagOrDigest: "latest"}
	if name, digest, ok := strings.Cut(path, "@"); ok {
		// A digest wins over a tag written beside it, as in the engine.
		ref.repository, ref.tagOrDigest = trimTag(name), digest
	} else {
		ref.repository = trimTag(path)
		if tag := tagOf(path); tag != "" {
			ref.tagOrDigest = tag
		}
	}
	if host == "docker.io" {
		ref.apiHost = dockerHubAPIHost
		if !strings.Contains(ref.repository, "/") {
			ref.repository = "library/" + ref.repository
		}
	}
	return ref, nil
}

// tagOf returns the tag after the colon in the last path segment of name, or
// "" when there is none. A colon earlier in the path would be a port, not a tag.
func tagOf(name string) string {
	last := name[strings.LastIndex(name, "/")+1:]
	_, tag, _ := strings.Cut(last, ":")
	return tag
}

// trimTag removes the tag, if any, from the last path segment of name.
func trimTag(name string) string {
	return strings.TrimSuffix(name, ":"+tagOf(name))
}

// looksLikeHost reports whether the first part of an image name is a registry
// host, by the engine's rule: it has a dot or a port, or is "localhost".
func looksLikeHost(part string) bool {
	return part == "localhost" || strings.ContainsAny(part, ".:")
}
