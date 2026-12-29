package registry

import (
	"fmt"
	"regexp"
	"strings"
)

// dockerHubAPIHost is where Docker Hub serves the registry API; the name
// docker.io only names the registry.
const dockerHubAPIHost = "registry-1.docker.io"

// ClusterHost is the host of the cluster's own registry in an image's name,
// as a container file names one of its images. No DNS knows it: each node's
// Podman is told the name goes to its loopback port (LoopbackAddr), and the
// daemon's own calls go through a client that takes them to the registry.
const ClusterHost = "registry.homestead.internal"

// reference is an image name split into the parts a registry request needs.
type reference struct {
	// apiHost is the host to send requests to.
	apiHost string
	// repository is the path of the image on that host.
	repository string
	// tagOrDigest is what to ask the manifests endpoint for.
	tagOrDigest string
}

// ClusterRepository returns the repository of the cluster's own registry that
// image names, at a tag or a digest; ok is false for an image of any other.
func ClusterRepository(image string) (repository string, ok bool) {
	ref, err := parseReference(image)
	if err != nil || ref.apiHost != ClusterHost {
		return "", false
	}
	return ref.repository, true
}

// Host returns the registry host of image as written, for error messages.
func Host(image string) string {
	host, _, _ := strings.Cut(image, "/")
	return host
}

// CheckReference returns an error when image is not a fully qualified
// reference: a registry host, a repository, and a tag or digest if any is
// written. A bare name such as busybox:1.37 would be looked up in whichever
// registries each node is set up with, so it is refused.
func CheckReference(image string) error {
	_, err := parseReference(image)
	return err
}

// Canonical returns image, a fully qualified reference, with what it leaves
// out written out, and the tag beside a digest left out, so that two
// references name the same tag or digest of a registry only if they are equal.
func Canonical(image string) (string, error) {
	ref, err := parseReference(image)
	if err != nil {
		return "", err
	}
	separator := ":"
	if _, ok := DigestIn(image); ok {
		separator = "@"
	}
	return ref.apiHost + "/" + ref.repository + separator + ref.tagOrDigest, nil
}

// DigestIn returns the digest that image, a fully qualified reference, names;
// ok is false if it names a tag.
func DigestIn(image string) (digest string, ok bool) {
	ref, err := parseReference(image)
	if err != nil || !digestPattern.MatchString(ref.tagOrDigest) {
		return "", false
	}
	return ref.tagOrDigest, true
}

// WithDigest returns the reference of the image digest in image's repository:
// image, a fully qualified reference, as it is written, with digest in place
// of its tag and of any digest it names.
func WithDigest(image, digest string) (string, error) {
	if err := CheckReference(image); err != nil {
		return "", err
	}
	if err := checkDigest(digest); err != nil {
		return "", err
	}
	name, _, _ := strings.Cut(image, "@")
	return trimTag(name) + "@" + digest, nil
}

// digestPattern is the form of a content digest: an algorithm, a colon and
// lowercase hex.
var digestPattern = regexp.MustCompile(`^[a-z0-9]+:[a-f0-9]+$`)

// checkDigest returns an error when digest is not <algorithm>:<hex>, so a
// digest never carries anything else into a request path.
func checkDigest(digest string) error {
	if !digestPattern.MatchString(digest) {
		return fmt.Errorf("the digest %q is not <algorithm>:<hex>", digest)
	}
	return nil
}

// parseReference splits a fully qualified image name into a registry
// reference. The registry host is required; a name without a tag asks for
// "latest", the same tag the container engine runs. An empty tag or digest
// is refused.
func parseReference(image string) (reference, error) {
	host, path, ok := strings.Cut(image, "/")
	if !ok || path == "" || !looksLikeHost(host) {
		return reference{}, fmt.Errorf("image %q must name its registry host and a repository", image)
	}
	ref := reference{apiHost: host, repository: path, tagOrDigest: "latest"}
	if name, digest, ok := strings.Cut(path, "@"); ok {
		// A digest wins over a tag written beside it, as in the engine.
		if err := checkDigest(digest); err != nil {
			return reference{}, fmt.Errorf("image %q: %w", image, err)
		}
		ref.repository, ref.tagOrDigest = trimTag(name), digest
	} else {
		ref.repository = trimTag(path)
		if hasTag(path) {
			if ref.tagOrDigest = tagOf(path); ref.tagOrDigest == "" {
				return reference{}, fmt.Errorf("image %q has an empty tag", image)
			}
		}
	}
	if ref.repository == "" {
		return reference{}, fmt.Errorf("image %q has no repository", image)
	}
	if host == "docker.io" {
		ref.apiHost = dockerHubAPIHost
		if !strings.Contains(ref.repository, "/") {
			ref.repository = "library/" + ref.repository
		}
	}
	return ref, nil
}

// hasTag reports whether the last path segment of name has a colon.
func hasTag(name string) bool {
	return strings.Contains(name[strings.LastIndex(name, "/")+1:], ":")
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
	last := strings.LastIndex(name, "/") + 1
	segment, _, _ := strings.Cut(name[last:], ":")
	return name[:last] + segment
}

// looksLikeHost reports whether the first part of an image name is a registry
// host, by the engine's rule: it has a dot or a port, or is "localhost".
func looksLikeHost(part string) bool {
	return part == "localhost" || strings.ContainsAny(part, ".:")
}
