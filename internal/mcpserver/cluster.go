package mcpserver

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/bytesize"
	"github.com/szatmary/homestead/internal/enumword"
	"github.com/szatmary/homestead/internal/registry"
)

func (s *server) addClusterTools(m *mcp.Server) {
	add(m, reads("list_network_folders", "List the network folders: each a folder on one node that containers on any node can use, by a NetworkFolder= line with its ID."), s.listNetworkFolders)
	add(m, reads("list_secrets", "List the names of the secrets. No tool shows a value."), s.listSecrets)
	add(m, reads("list_images", "List the images in the cluster's own registry, the latest of each repository first, and those containers use from elsewhere. A container file names one of the registry's as "+registry.ClusterHost+"/NAME."), s.listImages)
	add(m, reads("list_old_images", "List the images that take space and that nothing uses: on each node, and in the cluster's registry."), s.listOldImages)
	add(m, reads("check_images", "Ask the registries which containers have a newer image than they run. It downloads none: update_image does."), s.checkImages)
}

type listNetworkFoldersOut struct {
	Folders   []folderRow `json:"network_folders"`
	Truncated string      `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

type folderRow struct {
	Name     string   `json:"name"`
	ID       string   `json:"id"`
	Node     string   `json:"node" jsonschema:"the node the folder is on"`
	Path     string   `json:"path"`
	ReadOnly bool     `json:"read_only"`
	UsedBy   []string `json:"used_by" jsonschema:"the containers that use it"`
	Problems []string `json:"problems" jsonschema:"why nodes can't use it now"`
}

func (s *server) listNetworkFolders(ctx context.Context, _ struct{}) (listNetworkFoldersOut, error) {
	view, err := s.view(ctx)
	if err != nil {
		return listNetworkFoldersOut{}, err
	}
	rows := make([]folderRow, len(view.GetNetworkFolders()))
	for i, f := range view.GetNetworkFolders() {
		rows[i] = folderRow{Name: f.GetName(), ID: f.GetId(), Node: f.GetNodeName(), Path: f.GetPath(), ReadOnly: f.GetReadOnly(), UsedBy: list(f.GetUsedBy()), Problems: []string{}}
		if f.GetNodeRemoved() {
			rows[i].Problems = append(rows[i].Problems, "its node was removed from the cluster")
		}
		for _, p := range f.GetProblems() {
			rows[i].Problems = append(rows[i].Problems, p.GetNodeName()+": "+cleanLine(p.GetProblem()))
		}
	}
	left := room(resultLimit)
	out := listNetworkFoldersOut{Folders: fitFirst(&left, rows)}
	out.Truncated = shortened("first", len(out.Folders), len(rows), "network folders")
	return out, nil
}

type listSecretsOut struct {
	Names     []string `json:"names"`
	Truncated string   `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

func (s *server) listSecrets(ctx context.Context, _ struct{}) (listSecretsOut, error) {
	resp, err := s.secrets.ListNames(ctx, &pb.SecretsServiceListNamesRequest{})
	if err != nil {
		return listSecretsOut{}, err
	}
	left := room(resultLimit)
	out := listSecretsOut{Names: fitFirst(&left, resp.GetNames())}
	out.Truncated = shortened("first", len(out.Names), len(resp.GetNames()), "secrets")
	return out, nil
}

// imageRow is a tag in the cluster's registry.
type imageRow struct {
	Name   string   `json:"name" jsonschema:"repository:tag"`
	Size   string   `json:"size"`
	Pushed string   `json:"pushed"`
	UsedBy []string `json:"used_by" jsonschema:"the containers that name it"`
}

func imageRows(images []*pb.Image) []imageRow {
	rows := make([]imageRow, len(images))
	for i, img := range images {
		rows[i] = imageRow{Name: img.GetRepository() + ":" + img.GetTag(), Size: bytesize.Words(img.GetSizeBytes()), Pushed: when(img.GetPushedAt()), UsedBy: list(img.GetUsedBy())}
	}
	return rows
}

type listImagesOut struct {
	Images      []imageRow      `json:"images"`
	TotalSize   string          `json:"total_size" jsonschema:"what the registry takes"`
	PushAddress string          `json:"push_address" jsonschema:"where to push an image"`
	Others      []otherImageRow `json:"others" jsonschema:"the images containers use from other registries"`
	Truncated   string          `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

type otherImageRow struct {
	Name   string   `json:"name"`
	UsedBy []string `json:"used_by"`
}

func (s *server) listImages(ctx context.Context, _ struct{}) (listImagesOut, error) {
	resp, err := s.images.List(ctx, &pb.ImagesServiceListRequest{})
	if err != nil {
		return listImagesOut{}, err
	}
	images, others := imageRows(resp.GetImages()), make([]otherImageRow, len(resp.GetOthers()))
	for i, o := range resp.GetOthers() {
		others[i] = otherImageRow{o.GetName(), list(o.GetUsedBy())}
	}
	left := room(resultLimit)
	out := listImagesOut{TotalSize: bytesize.Words(resp.GetTotalBytes()), PushAddress: resp.GetPushAddress()}
	out.Images, out.Others = fitFirst(&left, images), fitFirst(&left, others)
	out.Truncated = shortened("first", len(out.Images)+len(out.Others), len(images)+len(others), "images")
	return out, nil
}

type checkImagesOut struct {
	Checks    []imageCheckRow `json:"checks"`
	Truncated string          `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

type imageCheckRow struct {
	Container  string `json:"container"`
	Image      string `json:"image" jsonschema:"as its file names it"`
	State      string `json:"state" jsonschema:"current, update available, fixed (its file names a digest, which never changes) or unknown"`
	Version    string `json:"version,omitempty" jsonschema:"with an update: the version it runs, if its maker labelled it"`
	NewVersion string `json:"new_version,omitempty" jsonschema:"with an update: the new one's version, if its maker labelled it"`
	Error      string `json:"error,omitempty" jsonschema:"why the state is unknown, or a version couldn't be read"`
}

func (s *server) checkImages(ctx context.Context, _ struct{}) (checkImagesOut, error) {
	resp, err := s.images.Check(ctx, &pb.ImagesServiceCheckRequest{})
	if err != nil {
		return checkImagesOut{}, err
	}
	rows := make([]imageCheckRow, len(resp.GetChecks()))
	for i, c := range resp.GetChecks() {
		rows[i] = imageCheckRow{Container: c.GetContainer(), Image: c.GetImage(), State: enumword.Plain(c.GetState()), Version: cleanLine(c.GetVersion()), NewVersion: cleanLine(c.GetNewVersion()), Error: cleanLine(c.GetError())}
	}
	left := room(resultLimit)
	out := checkImagesOut{Checks: fitFirst(&left, rows)}
	out.Truncated = shortened("first", len(out.Checks), len(rows), "containers")
	return out, nil
}

type listOldImagesOut struct {
	Nodes         []oldOnNodeRow `json:"nodes" jsonschema:"the connected nodes that have some, or that couldn't list them"`
	Registry      []imageRow     `json:"registry" jsonschema:"the old tags in the cluster's registry"`
	RegistryError string         `json:"registry_error,omitempty" jsonschema:"why the registry's couldn't be listed"`
	Truncated     string         `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

type oldOnNodeRow struct {
	Node   string        `json:"node"`
	Images []oldImageRow `json:"images" jsonschema:"the largest first"`
	Error  string        `json:"error,omitempty" jsonschema:"why they couldn't be listed"`
}

type oldImageRow struct {
	ID      string   `json:"id"`
	Names   []string `json:"names" jsonschema:"none once another image took its tag"`
	Size    string   `json:"size" jsonschema:"with the layers it shares with other images"`
	Created string   `json:"created"`
}

func (s *server) listOldImages(ctx context.Context, _ struct{}) (listOldImagesOut, error) {
	resp, err := s.images.ListOld(ctx, &pb.ImagesServiceListOldRequest{})
	if err != nil {
		return listOldImagesOut{}, err
	}
	left := room(resultLimit)
	registry := imageRows(resp.GetRegistry())
	out := listOldImagesOut{Nodes: []oldOnNodeRow{}, Registry: fitFirst(&left, registry), RegistryError: cleanLine(resp.GetRegistryError())}
	kept, all := len(out.Registry), len(registry)
	for _, n := range resp.GetNodes() {
		images := make([]oldImageRow, len(n.GetImages()))
		for i, img := range n.GetImages() {
			images[i] = oldImageRow{ID: img.GetId(), Names: list(img.GetNames()), Size: bytesize.Words(img.GetSizeBytes()), Created: when(img.GetCreatedAt())}
		}
		row := oldOnNodeRow{Node: n.GetNodeName(), Images: fitFirst(&left, images), Error: cleanLine(n.GetError())}
		out.Nodes = append(out.Nodes, row)
		kept, all = kept+len(row.Images), all+len(images)
	}
	out.Truncated = shortened("first", kept, all, "images")
	return out, nil
}
