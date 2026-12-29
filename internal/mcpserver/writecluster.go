package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"connectrpc.com/connect/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/named"
)

func (s *server) addNodeWriteTools(m *mcp.Server) {
	add(m, writes("update_node", "Rename a node, or set whether it builds images, or both. What isn't given stays.", hints{destroys: true, again: true}), s.updateNode)
	add(m, writes("share_device", "Share a device of a node with containers, under a name that a file gives in Device=. list_nodes shows the devices that can be shared, and their paths.", hints{again: true}), s.shareDevice)
	add(m, writes("unshare_device", "End the share of a device. The containers that use it stop, and wait for a device shared under that name.", hints{destroys: true, again: true, person: true}), s.unshareDevice)
}

type updateNodeIn struct {
	Node    string  `json:"node" jsonschema:"the node's name or ID"`
	NewName *string `json:"new_name,omitempty" jsonschema:"what to call it from now on"`
	Builds  *bool   `json:"builds_images,omitempty" jsonschema:"whether it builds the images of recipes"`
}

type updateNodeOut struct {
	Confirmed bool   `json:"confirmed" jsonschema:"false: the change is written, and another node has yet to confirm it"`
	Done      string `json:"done" jsonschema:"what was done"`
}

func (s *server) updateNode(ctx context.Context, in updateNodeIn) (updateNodeOut, error) {
	node, err := s.node(ctx, in.Node)
	if err != nil {
		return updateNodeOut{}, err
	}
	resp, err := s.nodes.Update(ctx, &pb.NodesServiceUpdateRequest{Id: node.GetId(), Name: in.NewName, Builds: in.Builds})
	if err != nil {
		return updateNodeOut{}, err
	}
	if !resp.GetConfirmed() {
		return updateNodeOut{Done: "The change is written, but no other node has confirmed it yet. It finishes on its own: don't send it again."}, nil
	}
	return updateNodeOut{Confirmed: true, Done: node.GetName() + " is changed."}, nil
}

type shareDeviceIn struct {
	Node string `json:"node" jsonschema:"the name or ID of the node the device is on"`
	Path string `json:"path" jsonschema:"the device's path, exactly as list_nodes gives it"`
	Name string `json:"name" jsonschema:"the name to share it under: lowercase letters, digits and -"`
}

func (s *server) shareDevice(ctx context.Context, in shareDeviceIn) (doneOut, error) {
	node, err := s.node(ctx, in.Node)
	if err != nil {
		return doneOut{}, err
	}
	if _, err := s.nodes.ShareDevice(ctx, &pb.NodesServiceShareDeviceRequest{NodeId: node.GetId(), Path: in.Path, Name: in.Name}); err != nil {
		return doneOut{}, err
	}
	return doneOut{fmt.Sprintf("The device is shared: a container uses it with Device=%s.", in.Name)}, nil
}

type unshareDeviceIn struct {
	Name string `json:"name" jsonschema:"the name the device is shared under"`
}

func (s *server) unshareDevice(ctx context.Context, in unshareDeviceIn) (doneOut, error) {
	if _, err := s.nodes.UnshareDevice(ctx, &pb.NodesServiceUnshareDeviceRequest{Name: in.Name}); err != nil {
		return doneOut{}, err
	}
	return doneOut{in.Name + " is shared no more."}, nil
}

func (s *server) addNetworkFolderWriteTools(m *mcp.Server) {
	add(m, writes("save_network_folder", "Change a network folder, or make one. If one has the name or ID, it is changed, and what isn't given stays. Otherwise a new one is made, which needs node, path and read_only. The folder must exist on its node. list_network_folders then says what still keeps nodes from using it.", hints{destroys: true, again: true}), s.saveNetworkFolder)
	add(m, writes("remove_network_folder", "Remove a network folder that no container uses. The folder on its node stays, with its files.", hints{destroys: true, again: true, person: true}), s.removeNetworkFolder)
}

type saveNetworkFolderIn struct {
	Name     string  `json:"name" jsonschema:"the name or ID of the one to change, or the name of a new one"`
	Node     *string `json:"node,omitempty" jsonschema:"the name or ID of the node the folder is on"`
	Path     *string `json:"path,omitempty" jsonschema:"the folder's absolute path on that node"`
	ReadOnly *bool   `json:"read_only,omitempty" jsonschema:"whether containers can only read it"`
	NewName  *string `json:"new_name,omitempty" jsonschema:"what to call one that exists from now on"`
}

type saveNetworkFolderOut struct {
	Created  bool   `json:"created" jsonschema:"it is new; otherwise one that was there is changed"`
	Name     string `json:"name"`
	ID       string `json:"id" jsonschema:"what a NetworkFolder= line names it by"`
	Node     string `json:"node"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"read_only"`
}

// saveNetworkFolder sends what in gives alone: what a network folder that
// exists keeps of the rest is the API's to say, as it writes.
func (s *server) saveNetworkFolder(ctx context.Context, in saveNetworkFolderIn) (saveNetworkFolderOut, error) {
	view, err := s.view(ctx)
	if err != nil {
		return saveNetworkFolderOut{}, err
	}
	folders := view.GetNetworkFolders()
	exists := slices.ContainsFunc(folders, func(f *pb.NetworkFolder) bool { return f.GetId() == in.Name || f.GetName() == in.Name })
	switch {
	case exists:
	case in.NewName != nil:
		return saveNetworkFolderOut{}, fmt.Errorf("no network folder is called %q, so none can get a new name", in.Name)
	case in.Node == nil || in.Path == nil || in.ReadOnly == nil:
		return saveNetworkFolderOut{}, fmt.Errorf("no network folder is called %q, and a new one needs node, path and read_only", in.Name)
	}
	var on *pb.Node
	if in.Node != nil {
		if on, err = s.node(ctx, *in.Node); err != nil {
			return saveNetworkFolderOut{}, err
		}
	}
	if !exists {
		resp, err := s.folders.Save(ctx, &pb.NetworkFoldersServiceSaveRequest{Name: in.Name, NodeId: on.GetId(), Path: *in.Path, ReadOnly: *in.ReadOnly})
		if err != nil {
			return saveNetworkFolderOut{}, err
		}
		return saveNetworkFolderOut{Created: true, Name: in.Name, ID: resp.GetId(), Node: on.GetName(), Path: *in.Path, ReadOnly: *in.ReadOnly}, nil
	}
	folder, err := named.Pick("network folder", folders, in.Name)
	if err != nil {
		return saveNetworkFolderOut{}, err
	}
	req := &pb.NetworkFoldersServiceUpdateRequest{Id: folder.GetId(), Name: in.NewName, Path: in.Path, ReadOnly: in.ReadOnly}
	if on != nil {
		req.NodeId = &on.Id
	}
	resp, err := s.folders.Update(ctx, req)
	if err != nil {
		return saveNetworkFolderOut{}, err
	}
	now := resp.GetNetworkFolder()
	return saveNetworkFolderOut{Name: now.GetName(), ID: now.GetId(), Node: now.GetNodeName(), Path: now.GetPath(), ReadOnly: now.GetReadOnly()}, nil
}

type removeNetworkFolderIn struct {
	Name string `json:"name" jsonschema:"the network folder's name or ID"`
}

func (s *server) removeNetworkFolder(ctx context.Context, in removeNetworkFolderIn) (doneOut, error) {
	view, err := s.view(ctx)
	if err != nil {
		return doneOut{}, err
	}
	folder, err := named.Pick("network folder", view.GetNetworkFolders(), in.Name)
	if err != nil {
		return doneOut{}, err
	}
	if _, err := s.folders.Remove(ctx, &pb.NetworkFoldersServiceRemoveRequest{Id: folder.GetId()}); err != nil {
		return doneOut{}, err
	}
	return doneOut{fmt.Sprintf("The network folder %s is removed. %s stays on its node, with its files.", folder.GetName(), folder.GetPath())}, nil
}

func (s *server) addImageWriteTools(m *mcp.Server) {
	add(m, writes("remove_old_images", "Remove images that nothing uses, of those list_old_images shows: from one node, with node and ids, from the cluster's registry, with registry_tags, or both. The cluster checks each again, and refuses them all if one is in use. What it doesn't find it names in not_found.", hints{destroys: true, again: true, person: true}), s.removeOldImages)
}

type removeOldImagesIn struct {
	Node string   `json:"node,omitempty" jsonschema:"the name or ID of the node to remove ids from"`
	IDs  []string `json:"ids,omitempty" jsonschema:"the whole IDs of images on node"`
	Tags []string `json:"registry_tags,omitempty" jsonschema:"images in the cluster's registry, each as repository:tag, with registry.homestead.internal/ before it or not"`
}

type removeOldImagesOut struct {
	Node      string   `json:"node,omitempty"`
	IDs       []string `json:"ids" jsonschema:"the images removed from node"`
	Tags      []string `json:"registry_tags" jsonschema:"the tags removed from the registry: their space is freed an hour after its last push"`
	NotFound  []string `json:"not_found" jsonschema:"those of ids that the node doesn't have, and of registry_tags that the registry doesn't: gone already, or never there"`
	Truncated string   `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

func (s *server) removeOldImages(ctx context.Context, in removeOldImagesIn) (removeOldImagesOut, error) {
	switch {
	case (in.Node == "") != (len(in.IDs) == 0):
		return removeOldImagesOut{}, errors.New("node and ids go together: give the node, and the IDs that list_old_images shows on it")
	case in.Node == "" && len(in.Tags) == 0:
		return removeOldImagesOut{}, errors.New("nothing to remove is given: give node and ids, or registry_tags")
	}
	var out removeOldImagesOut
	var ids, tags, notFound []string
	already := ""
	if in.Node != "" {
		node, err := s.node(ctx, in.Node)
		if err != nil {
			return removeOldImagesOut{}, err
		}
		resp, err := s.images.RemoveOld(ctx, &pb.ImagesServiceRemoveOldRequest{NodeId: node.GetId(), Ids: in.IDs})
		if err != nil {
			return removeOldImagesOut{}, partly(err, "")
		}
		out.Node = node.GetName()
		ids, notFound = without(in.IDs, resp.GetNotFound()), resp.GetNotFound()
		already = fmt.Sprintf("%d of the %d images given were removed from %s, but then the registry's failed: ", len(ids), len(in.IDs), out.Node)
	}
	if len(in.Tags) > 0 {
		resp, err := s.images.RemoveOldTags(ctx, &pb.ImagesServiceRemoveOldTagsRequest{Tags: in.Tags})
		if err != nil {
			return removeOldImagesOut{}, partly(err, already)
		}
		tags = without(in.Tags, resp.GetNotFound())
		notFound = append(notFound, resp.GetNotFound()...)
	}
	left := room(resultLimit)
	out.IDs, out.Tags, out.NotFound = fitFirst(&left, ids), fitFirst(&left, tags), fitFirst(&left, notFound)
	out.Truncated = shortened("first", len(out.IDs)+len(out.Tags)+len(out.NotFound), len(ids)+len(tags)+len(notFound), "images")
	return out, nil
}

// without returns those of all that aren't in some.
func without(all, some []string) []string {
	return slices.DeleteFunc(slices.Clone(all), func(one string) bool { return slices.Contains(some, one) })
}

// refusals are the codes with which the API refuses a removal of several
// images before it removes any. Any other may come once some are gone.
var refusals = []connect.Code{connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodeUnauthenticated, connect.CodePermissionDenied}

// partly is err, of a removal of several images, after already, which says
// what was removed before it.
func partly(err error, already string) error {
	says := already + toolError(err).Error()
	if !slices.Contains(refusals, connect.CodeOf(err)) {
		says += " (some of them may be removed: list_old_images shows what is left)"
	}
	return errors.New(says)
}
