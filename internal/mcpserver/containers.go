package mcpserver

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/enumword"
	"github.com/szatmary/homestead/internal/quadlet"
)

func (s *server) addContainerTools(m *mcp.Server) {
	add(m, reads("list_containers", "List the containers: image, and how each runs on its nodes. One that runs nowhere says why."), s.listContainers)
	add(m, reads("get_container", "Read one container: its whole file, its version, how it runs on each node, and why it doesn't run on the others. The value of each Environment= variable is shown as "+quadlet.Hidden+"."), s.getContainer)
	add(m, reads("check_container_file", "Check a container's file without storing it. It doesn't look whether the nodes, secrets, devices and network folders the file names exist."), s.checkContainerFile)
}

// onNodeRow is how a node runs a container.
type onNodeRow struct {
	Node      string   `json:"node"`
	State     string   `json:"state" jsonschema:"running, starting, stopped, failed, blocked, offline (the node isn't connected) or no report"`
	Detail    string   `json:"detail,omitempty" jsonschema:"why it failed or is blocked"`
	Since     string   `json:"running_since,omitempty"`
	NextStart string   `json:"next_start,omitempty" jsonschema:"when the node starts it again after a failure"`
	Restarts  uint32   `json:"restarts,omitempty" jsonschema:"how often the node has started it again"`
	Links     []string `json:"links,omitempty" jsonschema:"its web pages that answer"`
}

func onNodeRows(w *pb.Workload) []onNodeRow {
	rows := []onNodeRow{}
	for _, n := range w.GetNodes() {
		row := onNodeRow{
			Node:      n.GetNodeName(),
			State:     enumword.Plain(n.GetState()),
			Detail:    cleanLine(n.GetDetail()),
			Since:     when(n.GetRunningSince()),
			NextStart: when(n.GetNextStart()),
			Restarts:  n.GetRestarts(),
		}
		for _, l := range n.GetLinks() {
			row.Links = append(row.Links, l.GetUrl())
		}
		rows = append(rows, row)
	}
	return rows
}

// unplacedRow is why a container doesn't run on a node.
type unplacedRow struct {
	Node   string `json:"node"`
	Reason string `json:"reason"`
}

func unplacedRows(w *pb.Workload) []unplacedRow {
	rows := []unplacedRow{}
	for _, n := range w.GetUnplaced() {
		rows = append(rows, unplacedRow{n.GetNodeName(), cleanLine(n.GetReason())})
	}
	return rows
}

// imageNote says why w waits for its image's platforms, by which it is
// placed, or "" if they are known.
func imageNote(w *pb.Workload) string {
	switch {
	case w.GetPlatformsError() != "":
		return "The image's platforms can't be read: " + cleanLine(w.GetPlatformsError())
	case w.GetPlatformsRead() == nil:
		return "The image's platforms haven't been read yet, so it has no node yet."
	}
	return ""
}

type listContainersOut struct {
	Containers []containerRow `json:"containers"`
	Truncated  string         `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

type containerRow struct {
	Name      string        `json:"name"`
	Image     string        `json:"image"`
	Stopped   bool          `json:"stopped,omitempty" jsonschema:"it was stopped, and stays so until it is started"`
	Group     string        `json:"group,omitempty" jsonschema:"the containers of a group run on one node and share a network"`
	Nodes     []onNodeRow   `json:"nodes"`
	Unplaced  []unplacedRow `json:"unplaced,omitempty" jsonschema:"for one that runs nowhere: why not, by node"`
	ImageNote string        `json:"image_note,omitempty" jsonschema:"for one that runs nowhere: what is wrong with its image"`
}

func (s *server) listContainers(ctx context.Context, _ struct{}) (listContainersOut, error) {
	view, err := s.view(ctx)
	if err != nil {
		return listContainersOut{}, err
	}
	rows := make([]containerRow, len(view.GetWorkloads()))
	for i, w := range view.GetWorkloads() {
		rows[i] = containerRow{Name: w.GetName(), Image: w.GetFields().GetImage(), Stopped: w.GetStopped(), Group: w.GetFields().GetGroup(), Nodes: onNodeRows(w)}
		if len(w.GetNodes()) == 0 {
			rows[i].Unplaced, rows[i].ImageNote = unplacedRows(w), imageNote(w)
		}
	}
	left := room(resultLimit)
	out := listContainersOut{Containers: fitFirst(&left, rows)}
	if out.Truncated = shortened("first", len(out.Containers), len(rows), "containers"); out.Truncated != "" {
		out.Truncated += " get_container gives another by name."
	}
	return out, nil
}

type containerIn struct {
	Name string `json:"name" jsonschema:"the container's name"`
}

type getContainerOut struct {
	Name      string        `json:"name"`
	Version   string        `json:"version" jsonschema:"of the file: it changes as the file does"`
	File      string        `json:"file" jsonschema:"the whole Quadlet file, never shortened, with hidden values"`
	FileNote  string        `json:"file_note,omitempty" jsonschema:"what can't be seen in file"`
	Stopped   bool          `json:"stopped"`
	Nodes     []onNodeRow   `json:"nodes"`
	Unplaced  []unplacedRow `json:"unplaced" jsonschema:"the nodes it doesn't run on, and why"`
	ImageNote string        `json:"image_note,omitempty"`
	Ignored   []string      `json:"ignored" jsonschema:"the lines of the file that Homestead ignores, and why"`
	Copies    []copyRow     `json:"cluster_folder_copies" jsonschema:"the copies of its ClusterFolder= folders"`

	RunningImage string `json:"running_image,omitempty" jsonschema:"what update_image or go_back_image had it run; without one, it runs what its file's tag named as each node downloaded it"`
	CanGoBack    bool   `json:"can_go_back" jsonschema:"go_back_image has an image to go back to"`
	ImageChange  string `json:"image_change,omitempty" jsonschema:"downloading, while update_image or go_back_image is under way; or failed, and why, if the last one did: nothing changed"`
}

type copyRow struct {
	Folder string `json:"folder"`
	Node   string `json:"node"`
	State  string `json:"state" jsonschema:"in sync, behind, catching up, down, or not synced: the copy in use, while no other is connected"`
}

// getContainer gives a container's file whole, however long: one cut short,
// sent back, would lose the rest. The API takes at most 64 KiB. Its lines that
// are ignored come without their numbers: a hidden value that ran over
// several lines is shown on one, so the lines shown may have others.
func (s *server) getContainer(ctx context.Context, in containerIn) (getContainerOut, error) {
	w, err := s.container(ctx, in.Name)
	if err != nil {
		return getContainerOut{}, err
	}
	file, err := quadlet.HideEnvironment([]byte(w.GetFile()))
	if err != nil {
		return getContainerOut{}, fmt.Errorf("the file of %s can't be shown, as its values can't be hidden: %w", in.Name, err)
	}
	out := getContainerOut{
		Name:      w.GetName(),
		Version:   w.GetVersion(),
		File:      string(file),
		FileNote:  invisibleNote(string(file)),
		Stopped:   w.GetStopped(),
		Nodes:     onNodeRows(w),
		Unplaced:  unplacedRows(w),
		ImageNote: imageNote(w),
		Ignored:   messages(w.GetIgnored()),
		Copies:    []copyRow{},

		RunningImage: w.GetRunningImage(),
		CanGoBack:    w.GetCanGoBack(),
		ImageChange:  imageChange(w.GetImageChange()),
	}
	for _, c := range w.GetClusterCopies() {
		out.Copies = append(out.Copies, copyRow{Folder: c.GetFolder(), Node: c.GetNodeName(), State: enumword.Plain(c.GetState())})
	}
	return out, nil
}

// imageChange says how c, a change of a container's image, stands; "" if
// there is none.
func imageChange(c *pb.ImageChange) string {
	if c == nil {
		return ""
	}
	says := enumword.Plain(c.GetState())
	if c.GetError() != "" {
		says += ": " + cleanLine(c.GetError())
	}
	return says
}

// invisibleNote says which characters of file, a container's as it is shown,
// can't be seen, or "" if there are none. The file itself is shown as it is,
// so that it is the same once sent back.
func invisibleNote(file string) string {
	const most = 10 // how many the note names
	var found []string
	for i, text := range strings.Split(file, "\n") {
		unseen := map[rune]bool{}
		for _, r := range invisibles(text) {
			unseen[r] = true
		}
		for _, r := range strings.TrimSuffix(text, "\r") {
			if unicode.IsControl(r) && r != '\t' {
				unseen[r] = true
			}
		}
		for _, r := range slices.Sorted(maps.Keys(unseen)) {
			found = append(found, fmt.Sprintf("%U on line %d", r, i+1))
		}
	}
	if len(found) == 0 {
		return ""
	}
	names := strings.Join(found[:min(most, len(found))], ", ")
	if len(found) > most {
		names += " and more"
	}
	return "The file holds characters that can't be seen, shown as they are: " + names + "; tell the user of them, and send the file back with them unless they are to go."
}

type fileIn struct {
	File string `json:"file" jsonschema:"the whole Quadlet .container file, [Homestead] section included"`
}

type checkFileOut struct {
	OK        bool         `json:"ok" jsonschema:"the file has no problems and no refused lines"`
	Problems  []problemRow `json:"problems" jsonschema:"what is wrong with the file"`
	LeftOut   []problemRow `json:"left_out" jsonschema:"the lines Homestead refuses, and why: a file with one can't be stored"`
	Ignored   []problemRow `json:"ignored" jsonschema:"the lines Homestead ignores, and why: the file can be stored with them"`
	Truncated string       `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

// problemRow is something said of a line of a file.
type problemRow struct {
	Line    uint32 `json:"line" jsonschema:"counted from 1; 0 is the file as a whole"`
	Message string `json:"message"`
}

func problemRows(problems []*pb.WorkloadProblem) []problemRow {
	rows := make([]problemRow, len(problems))
	for i, p := range problems {
		rows[i] = problemRow{p.GetLine(), cleanLine(p.GetMessage())}
	}
	return rows
}

// messages returns what each of problems says, without its line.
func messages(problems []*pb.WorkloadProblem) []string {
	says := make([]string, len(problems))
	for i, p := range problems {
		says[i] = cleanLine(p.GetMessage())
	}
	return says
}

func (s *server) checkContainerFile(ctx context.Context, in fileIn) (checkFileOut, error) {
	resp, err := s.workloads.FieldsFromFile(ctx, &pb.WorkloadsServiceFieldsFromFileRequest{File: in.File})
	if err != nil {
		return checkFileOut{}, err
	}
	problems, leftOut, ignored := problemRows(resp.GetProblems()), problemRows(resp.GetLeftOut()), problemRows(resp.GetIgnored())
	left := room(resultLimit)
	out := checkFileOut{
		OK:       len(problems) == 0 && len(leftOut) == 0,
		Problems: fitFirst(&left, problems),
		LeftOut:  fitFirst(&left, leftOut),
		Ignored:  fitFirst(&left, ignored),
	}
	out.Truncated = shortened("first", len(out.Problems)+len(out.LeftOut)+len(out.Ignored), len(problems)+len(leftOut)+len(ignored), "lines")
	return out, nil
}
