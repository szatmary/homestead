package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"text/tabwriter"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/named"
	"github.com/szatmary/homestead/internal/printable"
)

// The network folder commands, which call NetworkFoldersService: folder list,
// folder add, folder set and folder rm. The folders themselves come with the
// containers, from WorkloadsService.List.

// listFolders is `homestead folder list`: a row for each network folder, with
// the ID a container file names it by, where it is, the containers that use it, and what keeps nodes from using
// it.
func (c *invocation) listFolders(args []string) error {
	if _, err := c.parse("folder list", args, NoOperand, noFlags); err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	folders, err := r.folderList()
	if err != nil {
		return err
	}
	if len(folders) == 0 {
		fmt.Fprintln(c.out, "No network folders.")
		return nil
	}
	tw := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tID\tNODE\tPATH\tREAD ONLY\tUSED BY\tPROBLEM")
	for _, f := range folders {
		readOnly := "no"
		if f.GetReadOnly() {
			readOnly = "yes"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", printable.Text(f.GetName()), f.GetId(), folderNode(f), printable.Text(f.GetPath()),
			readOnly, cell(strings.Join(f.GetUsedBy(), ", ")), cell(folderProblems(f)))
	}
	return tw.Flush()
}

// cell is s, text of the cluster, as a cell of a table: safe for a terminal,
// and "-" for none.
func cell(s string) string {
	if s = printable.Text(s); s != "" {
		return s
	}
	return "-"
}

// folderNode is the node f is on, as folder list shows it.
func folderNode(f *pb.NetworkFolder) string {
	switch {
	case f.GetNodeRemoved():
		return "removed node"
	case f.GetNodeName() == "":
		return "unknown node"
	}
	return printable.Text(f.GetNodeName())
}

// folderProblems is why nodes can't use f now. A problem of the folder's own
// node names that node already; another's is told by whose it is.
func folderProblems(f *pb.NetworkFolder) string {
	var problems []string
	for _, p := range f.GetProblems() {
		problem := p.GetProblem()
		if p.GetNodeId() != f.GetNodeId() {
			problem = p.GetNodeName() + ": " + problem
		}
		problems = append(problems, problem)
	}
	return strings.Join(problems, "; ")
}

// addFolder is `homestead folder add NAME --node NODE --path PATH
// [--read-only]`: it adds a network folder.
func (c *invocation) addFolder(args []string) error {
	var node, path string
	var readOnly bool
	name, err := c.parse("folder add", args, Operand{Name: "NAME"}, func(flags *flag.FlagSet) {
		flags.StringVar(&node, "node", "", "the name or ID of the node the folder is on")
		flags.StringVar(&path, "path", "", "the folder's absolute path on that node")
		flags.BoolVar(&readOnly, "read-only", false, "containers only read the folder")
	})
	if err != nil {
		return err
	}
	if node == "" || path == "" {
		return usageError{errors.New("folder add needs --node and --path")}
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	on, err := r.node(node)
	if err != nil {
		return err
	}
	req := &pb.NetworkFoldersServiceSaveRequest{Name: name, NodeId: on.GetId(), Path: path, ReadOnly: readOnly}
	resp, err := r.folders.Save(context.Background(), req)
	if err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Added network folder %s, id %s.\n", name, resp.GetId())
	return nil
}

// setFolder is `homestead folder set NAME [--name N] [--node NODE]
// [--path PATH] [--read-only yes|no]`: it changes what is given of a network
// folder, and leaves the rest.
func (c *invocation) setFolder(args []string) error {
	req := &pb.NetworkFoldersServiceUpdateRequest{}
	var node *string
	nameOrID, err := c.parse("folder set", args, Operand{Name: "NAME"}, func(flags *flag.FlagSet) {
		flags.Func("name", "the folder's new name", func(s string) error { req.Name = &s; return nil })
		flags.Func("node", "the name or ID of the node the folder is on", func(s string) error { node = &s; return nil })
		flags.Func("path", "the folder's absolute path on that node", func(s string) error { req.Path = &s; return nil })
		flags.Func("read-only", "whether containers only read the folder: yes or no", func(s string) error {
			yes, err := yesOrNo(s)
			req.ReadOnly = &yes
			return err
		})
	})
	if err != nil {
		return err
	}
	if req.Name == nil && node == nil && req.Path == nil && req.ReadOnly == nil {
		return usageError{errors.New("folder set needs --name, --node, --path or --read-only")}
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	folder, err := r.folder(nameOrID)
	if err != nil {
		return err
	}
	req.Id = folder.GetId()
	if node != nil {
		on, err := r.node(*node)
		if err != nil {
			return err
		}
		req.NodeId = &on.Id
	}
	if _, err := r.folders.Update(context.Background(), req); err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Changed network folder %s.\n", printable.Text(folder.GetName()))
	return nil
}

// removeFolder is `homestead folder rm NAME`: it removes a network folder
// that no container uses.
func (c *invocation) removeFolder(args []string) error {
	nameOrID, err := c.parse("folder rm", args, Operand{Name: "NAME"}, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	folder, err := r.folder(nameOrID)
	if err != nil {
		return err
	}
	if _, err := r.folders.Remove(context.Background(), &pb.NetworkFoldersServiceRemoveRequest{Id: folder.GetId()}); err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Removed network folder %s: the folder on its node stays, with its files.\n", printable.Text(folder.GetName()))
	return nil
}

// folderList returns the cluster's network folders.
func (r *remoteCluster) folderList() ([]*pb.NetworkFolder, error) {
	resp, err := r.workloads.List(context.Background(), &pb.WorkloadsServiceListRequest{})
	if err != nil {
		return nil, r.fail(err)
	}
	return resp.GetView().GetNetworkFolders(), nil
}

// folder returns the network folder whose name or ID is nameOrID.
func (r *remoteCluster) folder(nameOrID string) (*pb.NetworkFolder, error) {
	folders, err := r.folderList()
	if err != nil {
		return nil, err
	}
	return named.Pick("network folder", folders, nameOrID)
}

// node returns the approved node whose name or ID is nameOrID: only such a
// node has a network folder, or shares a device.
func (r *remoteCluster) node(nameOrID string) (*pb.Node, error) {
	resp, err := r.nodes.List(context.Background(), &pb.NodesServiceListRequest{})
	if err != nil {
		return nil, r.fail(err)
	}
	return named.ApprovedNode(resp.GetNodes(), nameOrID)
}
