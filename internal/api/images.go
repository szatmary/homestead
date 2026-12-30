package api

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/recipes"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
)

// imagesService is ImagesService: the images in the cluster's own registry,
// which it reads and deletes over the registry's own protocol, as a client
// of the registry would.
type imagesService struct {
	node Node
	// registry makes this node's own calls of the cluster's registry, which
	// need no login: whatever host a call's URL names, it goes to the
	// services in charge of the registry's folder.
	registry *http.Client
	// port is this node's port, which push_address names.
	port string
	// recipes reaches the services in charge of the recipes, which List names.
	recipes Recipes
	// oldImages and removeOldImages are Config.OldImages and
	// Config.RemoveOldImages.
	oldImages       func(ctx context.Context, node uuid.UUID, keep []string) ([]*pb.OldImage, error)
	removeOldImages func(ctx context.Context, node uuid.UUID, keep, ids []string) (notFound []string, err error)
	updates         *ImageUpdates // the changes of the containers' images, and the checks for them
}

// maxRegistryAnswer is the most bytes read of one answer of the registry:
// the largest manifest it takes. Its catalog and tag lists are far smaller.
const maxRegistryAnswer = 4 << 20

// List reads every tag of every repository from the registry, and the
// image each names, as public.proto states, and how each node's copy of the
// registry's folder stands (copiesOf). A repository or a tag deleted while
// it reads is left out.
func (s imagesService) List(ctx context.Context, _ *pb.ImagesServiceListRequest) (*pb.ImagesServiceListResponse, error) {
	push, err := s.pushAddress()
	if err != nil {
		return nil, err
	}
	recipeNames, err := s.recipeNames(ctx)
	if err != nil {
		return nil, err
	}
	nodes, err := records.Nodes(s.node.Store())
	if err != nil {
		return nil, err
	}
	copies, err := newCopySight(s.node, nodes)
	if err != nil {
		return nil, err
	}
	images, total, err := s.tags(ctx)
	if err != nil {
		return nil, err
	}
	others, err := s.others(images)
	if err != nil {
		return nil, err
	}
	return &pb.ImagesServiceListResponse{
		Images:        images,
		TotalBytes:    total,
		PushAddress:   push,
		Recipes:       recipeNames,
		ClusterCopies: copies.copiesOf(records.RegistryName, []string{records.RegistryFolder}, nodes),
		Others:        others,
	}, nil
}

// tags reads every tag from the registry, as ImagesServiceListResponse gives
// them, and the size of what they name in all.
func (s imagesService) tags(ctx context.Context) (images []*pb.Image, total uint64, err error) {
	var catalog struct {
		Repositories []string `json:"repositories"`
	}
	found, err := s.getJSON(ctx, "/v2/_catalog", &catalog)
	if err != nil {
		return nil, 0, err
	}
	if !found {
		return nil, 0, errors.New("api: the registry has no catalog")
	}
	blobs := map[string]uint64{}     // the size of each blob a tag names, by digest
	refs := map[*pb.Image][]string{} // the references that name each image
	for _, repo := range catalog.Repositories {
		var list struct {
			Tags []string `json:"tags"`
		}
		found, err := s.getJSON(ctx, "/v2/"+repo+"/tags/list", &list)
		if err != nil {
			return nil, 0, err
		}
		if !found {
			continue // the sweep deleted it, emptied, since the catalog named it
		}
		for _, tag := range list.Tags {
			if strings.HasPrefix(tag, recipes.BuildingPrefix) {
				continue // a platform of a build under way
			}
			m, found, err := s.manifest(ctx, repo, tag)
			if err != nil {
				return nil, 0, err
			}
			if !found {
				continue // deleted since the tags were listed
			}
			size, err := s.size(ctx, repo, m, blobs)
			if err != nil {
				return nil, 0, err
			}
			image := &pb.Image{Repository: repo, Tag: tag, Digest: m.digest, SizeBytes: size, PushedAt: timestamppb.New(m.pushed)}
			name := registry.ClusterHost + "/" + repo
			refs[image] = []string{name + ":" + tag, name + "@" + m.digest}
			// The registry keeps an index's images only while a tag names it.
			for _, d := range m.Manifests {
				refs[image] = append(refs[image], name+"@"+d.Digest)
			}
			images = append(images, image)
		}
	}
	for _, size := range blobs {
		total += size
	}
	// Read last, as reading the registry takes a while: RemoveOldTags must
	// not miss a container saved meanwhile.
	users, err := s.imageUsers()
	if err != nil {
		return nil, 0, err
	}
	for _, image := range images {
		for _, ref := range refs[image] {
			image.UsedBy = append(image.UsedBy, users[ref]...)
		}
		slices.Sort(image.UsedBy)
		// An index may name an image twice.
		image.UsedBy = slices.Compact(image.UsedBy)
	}
	slices.SortFunc(images, func(a, b *pb.Image) int {
		return cmp.Or(cmp.Compare(a.GetRepository(), b.GetRepository()),
			b.GetPushedAt().AsTime().Compare(a.GetPushedAt().AsTime()),
			cmp.Compare(b.GetTag(), a.GetTag()))
	})
	return images, total, nil
}

// others returns the images that containers use and that none of images, the
// registry's, is, as ImagesServiceListResponse gives them. Definitions that
// write one image differently name it once, as the first container does.
func (s imagesService) others(images []*pb.Image) ([]*pb.OtherImage, error) {
	inRegistry := map[string]bool{} // the containers that use the registry's, by name
	for _, image := range images {
		for _, name := range image.GetUsedBy() {
			inRegistry[name] = true
		}
	}
	all, err := records.Workloads(s.node.Store())
	if err != nil {
		return nil, err
	}
	slices.SortFunc(all, func(a, b records.Workload) int { return cmp.Compare(a.Name, b.Name) })
	var others []*pb.OtherImage
	byRef := map[string]*pb.OtherImage{}
	for _, w := range all {
		if inRegistry[w.Name] {
			continue
		}
		ref, err := registry.Canonical(w.Image)
		if err != nil {
			return nil, fmt.Errorf("api: the container %s: %w", w.Name, err)
		}
		other := byRef[ref]
		if other == nil {
			other = &pb.OtherImage{Name: w.Image}
			byRef[ref] = other
			others = append(others, other)
		}
		other.UsedBy = append(other.UsedBy, w.Name)
	}
	slices.SortFunc(others, func(a, b *pb.OtherImage) int { return cmp.Compare(a.GetName(), b.GetName()) })
	return others, nil
}

// imageUsers returns the names of the containers that use each image, by its
// canonical reference (registry.Canonical): the one a container's definition
// names, and, if an update pinned the container, the one it runs and the one
// it can go back to.
func (s imagesService) imageUsers() (map[string][]string, error) {
	all, err := records.Workloads(s.node.Store())
	if err != nil {
		return nil, err
	}
	users := map[string][]string{}
	for _, w := range all {
		refs, err := canonicalImages(w, w.Image, w.RunImage(), w.PreviousImage())
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			users[ref] = append(users[ref], w.Name)
		}
	}
	return users, nil
}

// canonicalImages returns the canonical references (registry.Canonical) of
// images, which are w's, each once; an empty one is none.
func canonicalImages(w records.Workload, images ...string) ([]string, error) {
	var refs []string
	for _, image := range images {
		if image == "" {
			continue
		}
		ref, err := registry.Canonical(image)
		if err != nil {
			return nil, fmt.Errorf("api: the container %s: %w", w.Name, err)
		}
		if !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	return refs, nil
}

// recipeNames returns the names of the recipes, sorted.
func (s imagesService) recipeNames(ctx context.Context) ([]string, error) {
	client, err := s.recipes.Services()
	if err != nil {
		return nil, unreachable(err)
	}
	got, err := client.List(ctx, &pb.RecipeServiceListRequest{})
	if err != nil {
		return nil, recipesFailed(err)
	}
	var names []string
	for _, r := range got.GetRecipes() {
		names = append(names, r.GetName())
	}
	slices.Sort(names)
	return names, nil
}

// Remove deletes the tag a request names, as public.proto states. It checks
// the repository and the tag first, by the registry's grammar, so that
// neither carries anything else into the call's path.
func (s imagesService) Remove(ctx context.Context, req *pb.ImagesServiceRemoveRequest) (*pb.ImagesServiceRemoveResponse, error) {
	repo, tag := req.GetRepository(), req.GetTag()
	if err := checkImage(repo, tag); err != nil {
		return nil, err
	}
	path := "/v2/" + repo + "/manifests/" + tag
	a, err := s.call(ctx, http.MethodDelete, path, "")
	if err != nil {
		return nil, err
	}
	switch a.status {
	case http.StatusAccepted:
		return &pb.ImagesServiceRemoveResponse{}, nil
	case http.StatusNotFound:
		return nil, connect.Errorf(connect.CodeNotFound, "no image %s:%s", repo, tag)
	}
	return nil, a.unexpected(http.MethodDelete, path)
}

// checkImage returns an InvalidArgument error unless repo and tag name an
// image by the registry's grammar.
func checkImage(repo, tag string) error {
	for _, err := range []error{ociregistry.CheckName(repo), ociregistry.CheckTag(tag)} {
		if err != nil {
			return connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
		}
	}
	return nil
}

// pushAddress is where a client pushes to this node: its hostname under
// .local, which its web certificate names, and its port.
func (s imagesService) pushAddress() (string, error) {
	rec, ok, err := records.Node(s.node.Store(), s.node.ID())
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("api: the store holds no record of this node, %s", s.node.ID())
	}
	return localAddress(rec.GetHostname(), s.port), nil
}

// manifest is a manifest of the registry's: its digest, and what it names,
// which its media type says.
type manifest struct {
	digest string
	pushed time.Time // when the tag it was read by was last pushed; zero if it was read by its digest
	index  bool
	// Config and Layers are an image's: its blobs.
	Config descriptor   `json:"config"`
	Layers []descriptor `json:"layers"`
	// Manifests are an index's: the manifests of its images.
	Manifests []descriptor `json:"manifests"`
}

// descriptor names a blob, or a manifest of an index, and its size.
type descriptor struct {
	Digest string `json:"digest"`
	Size   uint64 `json:"size"`
}

// manifest reads the manifest ref, a tag or a digest, names in repo. found
// is false when the registry holds none.
func (s imagesService) manifest(ctx context.Context, repo, ref string) (m manifest, found bool, err error) {
	path := "/v2/" + repo + "/manifests/" + ref
	a, err := s.call(ctx, http.MethodGet, path, registry.AcceptManifests)
	switch {
	case err != nil:
		return manifest{}, false, err
	case a.status == http.StatusNotFound:
		return manifest{}, false, nil
	case a.status != http.StatusOK:
		return manifest{}, false, a.unexpected(http.MethodGet, path)
	}
	mediaType, _, err := mime.ParseMediaType(a.contentType)
	if err != nil {
		return manifest{}, false, fmt.Errorf("api: the registry's manifest %s of %s has the Content-Type %q: %w", ref, repo, a.contentType, err)
	}
	switch mediaType {
	case registry.OCIIndex, registry.DockerManifestList:
		m.index = true
	case registry.OCIManifest, registry.DockerManifest:
	default:
		return manifest{}, false, fmt.Errorf("api: the registry's manifest %s of %s has the media type %q, which it takes from no push", ref, repo, mediaType)
	}
	if err := json.Unmarshal(a.body, &m); err != nil {
		return manifest{}, false, fmt.Errorf("api: the registry's manifest %s of %s: %w", ref, repo, err)
	}
	sum := sha256.Sum256(a.body)
	m.digest = "sha256:" + hex.EncodeToString(sum[:])
	if !strings.Contains(ref, ":") {
		if m.pushed, err = http.ParseTime(a.lastModified); err != nil {
			return manifest{}, false, fmt.Errorf("api: when %s of %s was pushed: %w", ref, repo, err)
		}
	}
	return m, true, nil
}

// size returns the size of m's image, of repo: its configuration and its
// layers; or, for an index, the sum of its images', each of which it reads.
// It adds the size of each blob it counts to blobs, by digest.
func (s imagesService) size(ctx context.Context, repo string, m manifest, blobs map[string]uint64) (uint64, error) {
	if !m.index {
		var size uint64
		for _, b := range append([]descriptor{m.Config}, m.Layers...) {
			blobs[b.Digest] = b.Size
			size += b.Size
		}
		return size, nil
	}
	var size uint64
	for _, d := range m.Manifests {
		image, found, err := s.manifest(ctx, repo, d.Digest)
		if err != nil {
			return 0, err
		}
		if !found {
			// The registry deletes a manifest by its digest whatever index
			// names it: its size is left out, as a tag deleted is.
			continue
		}
		n, err := s.size(ctx, repo, image, blobs)
		if err != nil {
			return 0, err
		}
		size += n
	}
	return size, nil
}

// getJSON reads the registry's JSON answer to a GET of path into v. found
// is false when the registry answers 404: what path names is gone.
func (s imagesService) getJSON(ctx context.Context, path string, v any) (found bool, err error) {
	a, err := s.call(ctx, http.MethodGet, path, "application/json")
	switch {
	case err != nil:
		return false, err
	case a.status == http.StatusNotFound:
		return false, nil
	case a.status != http.StatusOK:
		return false, a.unexpected(http.MethodGet, path)
	}
	if err := json.Unmarshal(a.body, v); err != nil {
		return false, fmt.Errorf("api: the registry's answer to GET %s: %w", path, err)
	}
	return true, nil
}

// registryAnswer is the registry's answer to one call.
type registryAnswer struct {
	status       int
	contentType  string
	lastModified string
	body         []byte
}

// unexpected is the error of a, an answer the call of method at path
// doesn't expect: the node's failure, which the caller is told nothing of.
func (a registryAnswer) unexpected(method, path string) error {
	return fmt.Errorf("api: the registry answered %d to %s %s: %s", a.status, method, path, a.body)
}

// call makes one call of the registry: method at path, accepting accept,
// if set. A call the registry doesn't answer, or answers 503, as while its
// copy in charge moves, is Unavailable; the caller reads any other answer.
func (s imagesService) call(ctx context.Context, method, path, accept string) (registryAnswer, error) {
	// The client sends the call to the copy in charge, whatever host the URL
	// names.
	req, err := http.NewRequestWithContext(ctx, method, "https://"+registry.ClusterHost+path, nil)
	if err != nil {
		return registryAnswer{}, err
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := s.registry.Do(req)
	if err != nil {
		// The URL's host is the same in every call, and names no machine.
		if u, ok := errors.AsType[*url.Error](err); ok {
			err = u.Err
		}
		return registryAnswer{}, unreachable(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRegistryAnswer+1))
	switch {
	case err != nil:
		return registryAnswer{}, unreachable(err)
	case resp.StatusCode == http.StatusServiceUnavailable:
		return registryAnswer{}, unreachable(fmt.Errorf("it answered %s", resp.Status))
	case len(body) > maxRegistryAnswer:
		return registryAnswer{}, fmt.Errorf("api: the registry's answer to %s %s is over %d bytes", method, path, maxRegistryAnswer)
	}
	return registryAnswer{status: resp.StatusCode, contentType: resp.Header.Get("Content-Type"), lastModified: resp.Header.Get("Last-Modified"), body: body}, nil
}

// unreachable is the Unavailable of a call of the registry that got no
// answer, for why, or a 503: the caller calls again. Its message is why
// alone, which the page and the command line each lead with words of their
// own.
func unreachable(why error) error {
	return connect.NewError(connect.CodeUnavailable, why.Error()).WithCause(why)
}
