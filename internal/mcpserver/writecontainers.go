package mcpserver

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/quadlet"
)

func (s *server) addContainerWriteTools(m *mcp.Server) {
	add(m, writes("create_container", "Store a new container, which the cluster then places on nodes and starts. list_containers may not show it for a moment. Check its file with check_container_file first. The secrets it names must exist: a person sets them.", hints{again: true, outside: true}), s.createContainer)
	add(m, writes("update_container", "Replace a container's whole file. Send the version and the file that get_container gave, the file with your change and each NAME="+quadlet.Hidden+" kept, which stands for the stored value. A container changed since is refused: read it again. A file that no longer names a secret the stored one names is refused, unless drop_secrets names it: the secret is then deleted for good, unless another container or a recipe uses it, and only a person can set it again. Saving a change restarts the container, and get_container may give the file before it for a moment.", hints{destroys: true, again: true, outside: true}), s.updateContainer)
	add(m, writes("start_container", "Start a container that was stopped. list_containers shows how it comes up.", hints{again: true, outside: true}), s.startContainer)
	add(m, writes("stop_container", "Stop every copy of a container, until start_container. It keeps its nodes, folders and logs.", hints{destroys: true, again: true}), s.stopContainer)
	add(m, writes("restart_container", "Restart each copy of a container once.", hints{destroys: true, outside: true}), s.restartContainer)
	add(m, writes("update_image", "Have a container run the image its file's tag names now, which check_images finds. Its nodes download it first, while the old one runs, and then restart the container. Containers that use its network restart with it. The file stays as it is. The new version may change the app's data, which go_back_image doesn't undo. It returns as the download begins: get_container shows how it goes, and running_image is the new one once it is done.", hints{destroys: true, again: true, outside: true}), s.updateImage)
	add(m, writes("go_back_image", "Have a container run the image it ran before its last update_image or go_back_image, by the same steps: called twice, it ends where it began. Containers that use its network restart with it. It doesn't bring back what the app changed in its folders.", hints{destroys: true, outside: true}), s.goBackImage)
	add(m, writes("move_container", "Move a container's copy off a node that is disconnected, to another node that the cluster picks. It is for a container with Failover=stay, which otherwise waits for its node. The data in its LocalFolder= folders stays on the old node: the container starts with empty ones on the new one.", hints{destroys: true, again: true, outside: true}), s.moveContainer)
	add(m, writes("remove_container", "Remove a container from the cluster. Its folders and secrets stay, unless delete_data is true. A node that is off then deletes its folders once it is back.", hints{destroys: true, again: true, person: true}), s.removeContainer)
}

type createContainerIn struct {
	Name string `json:"name" jsonschema:"lowercase letters, digits and -, at most 63 characters"`
	File string `json:"file" jsonschema:"the whole Quadlet .container file, [Homestead] section included"`
}

type createContainerOut struct {
	Version   string   `json:"version" jsonschema:"of the file, as stored"`
	Ignored   []string `json:"ignored" jsonschema:"the lines of the file that Homestead ignores, and why"`
	Truncated string   `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

func (s *server) createContainer(ctx context.Context, in createContainerIn) (createContainerOut, error) {
	// There are no stored values: this only refuses hidden ones.
	file, err := quadlet.RestoreEnvironment([]byte(in.File), nil)
	if err != nil {
		return createContainerOut{}, err
	}
	resp, err := s.workloads.Create(ctx, &pb.WorkloadsServiceCreateRequest{Name: in.Name, Source: fileSource(file)})
	if err != nil {
		return createContainerOut{}, err
	}
	out := createContainerOut{Version: resp.GetVersion()}
	out.Ignored, out.Truncated = fitIgnored(resp.GetIgnored())
	return out, nil
}

type updateContainerIn struct {
	Name    string `json:"name" jsonschema:"the container's name"`
	Version string `json:"version" jsonschema:"the version that get_container gave with the file you changed"`
	File    string `json:"file" jsonschema:"the whole file, which replaces the stored one"`
	// DropSecrets is what the caller agrees to lose: no person is asked
	// about this tool, as one is about remove_container.
	DropSecrets []string `json:"drop_secrets,omitempty" jsonschema:"each secret that the stored file names and yours is meant to leave out; ask the person first"`
}

type updateContainerOut struct {
	Version   string   `json:"version" jsonschema:"of the file, as stored now"`
	Dropped   []string `json:"secrets_no_longer_named" jsonschema:"the secrets that the old file named and the new one doesn't: each was deleted, unless another container or a recipe uses it"`
	Ignored   []string `json:"ignored" jsonschema:"the lines of the file that Homestead ignores, and why"`
	Truncated string   `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

// updateContainer restores the hidden values from the stored file only if
// that is the file the caller read: another's values could be other ones. The
// API checks the version again with the write.
func (s *server) updateContainer(ctx context.Context, in updateContainerIn) (updateContainerOut, error) {
	w, err := s.container(ctx, in.Name)
	if err != nil {
		return updateContainerOut{}, err
	}
	if w.GetVersion() != in.Version {
		return updateContainerOut{}, fmt.Errorf("%s has changed since that version: read it again with get_container, and make your change in the file it gives", in.Name)
	}
	file, err := quadlet.RestoreEnvironment([]byte(in.File), []byte(w.GetFile()))
	if err != nil {
		return updateContainerOut{}, err
	}
	dropped, err := s.droppedSecrets(ctx, w, file)
	if err != nil {
		return updateContainerOut{}, err
	}
	unagreed := slices.DeleteFunc(slices.Clone(dropped), func(name string) bool { return slices.Contains(in.DropSecrets, name) })
	if len(unagreed) > 0 {
		return updateContainerOut{}, fmt.Errorf("nothing is changed: the file no longer names %s: a secret that nothing else uses is then deleted for good, and only a person can set it again. Keep its Secret= line, or, if the person wants it gone, name it in drop_secrets", strings.Join(unagreed, ", "))
	}
	resp, err := s.workloads.Update(ctx, &pb.WorkloadsServiceUpdateRequest{Name: in.Name, Version: in.Version, Source: fileSource(file)})
	if err != nil {
		return updateContainerOut{}, err
	}
	out := updateContainerOut{Version: resp.GetVersion(), Dropped: dropped}
	out.Ignored, out.Truncated = fitIgnored(resp.GetIgnored())
	return out, nil
}

// droppedSecrets returns the names of the secrets that w names and file, which
// is to replace its file, doesn't: none for a file with a problem or a line
// that Homestead refuses, as Update refuses it, and says why.
func (s *server) droppedSecrets(ctx context.Context, w *pb.Workload, file []byte) ([]string, error) {
	dropped := secretNames(w.GetFields())
	if len(dropped) == 0 {
		return dropped, nil
	}
	resp, err := s.workloads.FieldsFromFile(ctx, &pb.WorkloadsServiceFieldsFromFileRequest{File: string(file)})
	if err != nil {
		return nil, err
	}
	if len(resp.GetProblems()) > 0 || len(resp.GetLeftOut()) > 0 {
		return []string{}, nil
	}
	now := secretNames(resp.GetFields())
	return slices.DeleteFunc(dropped, func(name string) bool { return slices.Contains(now, name) }), nil
}

// secretNames returns the names of the secrets that a container with the
// fields f gets, sorted, each once.
func secretNames(f *pb.WorkloadFields) []string {
	names := []string{}
	for _, e := range f.GetEnvironment() {
		if e.GetSecret() != "" {
			names = append(names, e.GetSecret())
		}
	}
	for _, file := range f.GetSecretFiles() {
		names = append(names, file.GetSecret())
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// fileSource is file as a definition that the API takes.
func fileSource(file []byte) *pb.WorkloadSource {
	return &pb.WorkloadSource{Source: &pb.WorkloadSource_File{File: string(file)}}
}

// fitIgnored returns the messages of ignored, the lines of a saved file that
// Homestead ignores, that fit in an answer, and what was left out.
func fitIgnored(ignored []*pb.WorkloadProblem) (kept []string, truncated string) {
	left := room(resultLimit)
	kept = fitFirst(&left, messages(ignored))
	return kept, shortened("first", len(kept), len(ignored), "ignored lines")
}

func (s *server) startContainer(ctx context.Context, in containerIn) (doneOut, error) {
	if _, err := s.workloads.Start(ctx, &pb.WorkloadsServiceStartRequest{Name: in.Name}); err != nil {
		return doneOut{}, err
	}
	return doneOut{in.Name + " is set to run: its nodes start it now."}, nil
}

func (s *server) stopContainer(ctx context.Context, in containerIn) (doneOut, error) {
	if _, err := s.workloads.Stop(ctx, &pb.WorkloadsServiceStopRequest{Name: in.Name}); err != nil {
		return doneOut{}, err
	}
	return doneOut{in.Name + " is set to be stopped: its nodes stop it now, and one that is away once it is back."}, nil
}

func (s *server) restartContainer(ctx context.Context, in containerIn) (doneOut, error) {
	if _, err := s.workloads.Restart(ctx, &pb.WorkloadsServiceRestartRequest{Name: in.Name}); err != nil {
		return doneOut{}, err
	}
	return doneOut{in.Name + " is set to restart: its nodes restart it now, and one that is away once it is back."}, nil
}

func (s *server) updateImage(ctx context.Context, in containerIn) (doneOut, error) {
	resp, err := s.workloads.UpdateImage(ctx, &pb.WorkloadsServiceUpdateImageRequest{Name: in.Name})
	if err != nil {
		return doneOut{}, err
	}
	return downloading(in.Name, resp.GetImage()), nil
}

func (s *server) goBackImage(ctx context.Context, in containerIn) (doneOut, error) {
	resp, err := s.workloads.GoBack(ctx, &pb.WorkloadsServiceGoBackRequest{Name: in.Name})
	if err != nil {
		return doneOut{}, err
	}
	return downloading(in.Name, resp.GetImage()), nil
}

// downloading says that a change of the image of the container name, to image,
// has begun.
func downloading(name, image string) doneOut {
	return doneOut{fmt.Sprintf("The nodes of %s download %s now, and it restarts with it once all have it: get_container shows how that goes.", name, image)}
}

type moveContainerIn struct {
	Name string `json:"name" jsonschema:"the container's name"`
	Node string `json:"node" jsonschema:"the name or ID of the disconnected node that its copy leaves"`
}

func (s *server) moveContainer(ctx context.Context, in moveContainerIn) (doneOut, error) {
	node, err := s.node(ctx, in.Node)
	if err != nil {
		return doneOut{}, err
	}
	if _, err := s.workloads.Move(ctx, &pb.WorkloadsServiceMoveRequest{Name: in.Name, NodeId: node.GetId()}); err != nil {
		return doneOut{}, err
	}
	return doneOut{fmt.Sprintf("%s left %s for another node, which list_containers shows. %[2]s removes its copy when it is back.", in.Name, node.GetName())}, nil
}

type removeContainerIn struct {
	Name       string `json:"name" jsonschema:"the container's name"`
	DeleteData bool   `json:"delete_data,omitempty" jsonschema:"also delete, for good, its Local and Cluster folders on every node and the secrets that no other container and no recipe uses; false by default"`
}

func (s *server) removeContainer(ctx context.Context, in removeContainerIn) (doneOut, error) {
	if _, err := s.workloads.Remove(ctx, &pb.WorkloadsServiceRemoveRequest{Name: in.Name, DeleteData: in.DeleteData}); err != nil {
		return doneOut{}, err
	}
	if in.DeleteData {
		return doneOut{in.Name + " is removed, with its Local and Cluster folders and the secrets that no other container and no recipe uses."}, nil
	}
	return doneOut{in.Name + " is removed. Its Local and Cluster folders and its secrets stay."}, nil
}
