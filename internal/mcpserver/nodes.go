package mcpserver

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/bytesize"
	"github.com/szatmary/homestead/internal/enumword"
	"github.com/szatmary/homestead/internal/named"
)

func (s *server) addNodeTools(m *mcp.Server) {
	add(m, reads("list_nodes", "List the cluster's nodes: state, hardware, use, what the Doctor found wrong, and the devices that are or can be shared with containers."), s.listNodes)
}

type listNodesIn struct {
	Node string `json:"node,omitempty" jsonschema:"a node's name or ID, to list it alone"`
}

type listNodesOut struct {
	Note      string    `json:"note"`
	Nodes     []nodeRow `json:"nodes"`
	Truncated string    `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

type nodeRow struct {
	Name      string      `json:"name"`
	ID        string      `json:"id"`
	State     string      `json:"state" jsonschema:"approved, or pending: it asked to join, and a person has to approve it; what it says of itself but its name and numbers is left out"`
	Connected bool        `json:"connected"`
	Leader    bool        `json:"leader"`
	Skewed    bool        `json:"clock_skewed,omitempty" jsonschema:"its clock and another node's are too far apart, and they share no records until that ends"`
	NoDataKey bool        `json:"missing_data_key,omitempty" jsonschema:"it can't open the cluster's secrets, or lead, until another node gives it the key"`
	System    string      `json:"system,omitempty" jsonschema:"operating system and architecture, such as linux/arm64"`
	CPU       string      `json:"cpu"`
	Memory    string      `json:"memory"`
	GPU       string      `json:"gpu,omitempty"`
	Disks     []string    `json:"disks"`
	LastHeard string      `json:"last_heard,omitempty"`
	Builds    bool        `json:"builds_images"`
	Problems  []checkRow  `json:"problems" jsonschema:"the Doctor's checks that are not ok"`
	Devices   []deviceRow `json:"devices" jsonschema:"the devices that can be shared with containers, and the shares; not those that can't be"`
}

type checkRow struct {
	Check      string   `json:"check"`
	Found      string   `json:"found,omitempty"`
	Fix        string   `json:"fix,omitempty" jsonschema:"how a person fixes it; for a note, what it says"`
	Note       bool     `json:"note,omitempty" jsonschema:"it is information, and nothing to fix"`
	Containers []string `json:"containers,omitempty" jsonschema:"the containers it affects, if it doesn't affect the whole node"`
}

type deviceRow struct {
	Share  string   `json:"share,omitempty" jsonschema:"the name it is shared under, which a file gives in Device=; none if it isn't shared"`
	Kind   string   `json:"kind,omitempty"`
	Name   string   `json:"name,omitempty"`
	Path   string   `json:"path,omitempty" jsonschema:"what names the device on its node"`
	UsedBy []string `json:"used_by,omitempty" jsonschema:"the containers that use it"`
	Note   string   `json:"note,omitempty"`
}

func (s *server) listNodes(ctx context.Context, in listNodesIn) (listNodesOut, error) {
	nodes, err := s.allNodes(ctx)
	if err != nil {
		return listNodesOut{}, err
	}
	if in.Node != "" {
		one, err := named.Pick("node", nodes, in.Node)
		if err != nil {
			return listNodesOut{}, err
		}
		nodes = []*pb.Node{one}
	}
	rows := make([]nodeRow, len(nodes))
	for i, n := range nodes {
		rows[i] = nodeRowOf(n)
	}
	left := room(resultLimit)
	out := listNodesOut{Note: readNote, Nodes: fitFirst(&left, rows)}
	if out.Truncated = shortened("first", len(out.Nodes), len(rows), "nodes"); out.Truncated != "" {
		out.Truncated += " Give node to list another."
	}
	return out, nil
}

// nodeRowOf returns n as an answer gives it. A pending node, which nobody
// approved and any machine on the network can be, has none of its own words
// in it but its name.
func nodeRowOf(n *pb.Node) nodeRow {
	f, u := n.GetFacts(), n.GetUsage()
	row := nodeRow{
		Name:      nodeWords(n.GetName()),
		ID:        n.GetId(),
		State:     enumword.Plain(n.GetState()),
		Connected: n.GetConnected(),
		Leader:    n.GetLeader(),
		Skewed:    n.GetSkewed(),
		NoDataKey: n.GetMissingDataKey(),
		CPU:       fmt.Sprintf("%d cores", f.GetCores()),
		Memory:    bytesize.Words(f.GetMemTotalBytes()),
		Disks:     []string{},
		LastHeard: when(n.GetLastHeard()),
		Builds:    n.GetBuilds(),
		Problems:  []checkRow{},
		Devices:   []deviceRow{},
	}
	if n.GetState() == pb.NodeState_NODE_STATE_PENDING {
		return row
	}
	row.System = nodeWords(f.GetOs()) + "/" + nodeWords(f.GetArch())
	if f.GetOsVersion() != "" {
		row.System += " " + nodeWords(f.GetOsVersion())
	}
	if f.GetCpuModel() != "" {
		row.CPU += ", " + nodeWords(f.GetCpuModel())
	}
	row.GPU = nodeWords(f.GetGpuModel())
	measured := map[string]*pb.DiskMeasurement{} // by mount; none for a disk not read
	if u != nil {
		row.CPU += fmt.Sprintf(", %.0f%% used", u.GetCpuPercent())
		row.Memory = usedOf(u.GetMemUsedBytes(), f.GetMemTotalBytes())
		if gpu := u.GetGpu().GetMeasured(); gpu != nil {
			row.GPU = fmt.Sprintf("%s, %.0f%% used", row.GPU, gpu.GetPercent())
		}
		for _, d := range u.GetDisks() {
			measured[d.GetMount()] = d.GetMeasured()
		}
	}
	for _, d := range f.GetDisks() {
		size := bytesize.Words(d.GetTotalBytes())
		if m := measured[d.GetMount()]; m != nil {
			size = usedOf(m.GetUsedBytes(), m.GetTotalBytes())
		}
		row.Disks = append(row.Disks, nodeWords(d.GetMount())+": "+size)
	}
	for _, c := range n.GetChecks() {
		if !c.GetOk() {
			problem := checkRow{Check: nodeWords(c.GetName()), Found: nodeWords(c.GetFound()), Fix: nodeWords(c.GetFix()), Note: c.GetNote()}
			for _, name := range c.GetContainers() {
				problem.Containers = append(problem.Containers, nodeWords(name))
			}
			row.Problems = append(row.Problems, problem)
		}
	}
	for _, d := range n.GetDevices() {
		if d.GetShare() == "" && d.GetDevice().GetRefused() != "" {
			continue
		}
		r := deviceRow{Share: d.GetShare(), UsedBy: d.GetUsedBy(), Note: nodeWords(d.GetNote())}
		if device := d.GetDevice(); device != nil {
			r.Kind, r.Name, r.Path = enumword.Plain(device.GetKind()), nodeWords(device.GetName()), nodeWords(device.GetPath())
		}
		row.Devices = append(row.Devices, r)
	}
	return row
}

// usedOf says how much of a memory's or disk's total bytes is used.
func usedOf(used, total uint64) string {
	return bytesize.Words(used) + " of " + bytesize.Words(total) + " used"
}
