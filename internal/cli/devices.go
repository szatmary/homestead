package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/enumword"
)

// The device commands, which call NodesService: device list, device share
// and device unshare.

// deviceLine is a row of device list.
type deviceLine struct {
	node, path, what, share, usedBy, note string
}

// listDevices is `homestead device list`: a row for each device of each node
// that is shared with containers or can be, and for each share that waits for
// its device; then how many devices of each node can't be used in containers.
func (c *invocation) listDevices(args []string) error {
	if _, err := c.parse("device list", args, NoOperand, noFlags); err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.nodes.List(context.Background(), &pb.NodesServiceListRequest{})
	if err != nil {
		return r.fail(err)
	}
	rows, unusable := deviceLines(resp.GetNodes())
	if len(rows) == 0 {
		fmt.Fprintln(c.out, "No devices.")
	} else {
		tw := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "NODE\tDEVICE\tWHAT\tSHARED AS\tUSED BY\tNOTE")
		for _, d := range rows {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", cell(d.node), cell(d.path), cell(d.what), cell(d.share), cell(d.usedBy), cell(d.note))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	for _, line := range unusable {
		fmt.Fprintln(c.out, line)
	}
	return nil
}

// deviceLines returns the rows of nodes' devices that device list shows, and
// a line for each node with devices it leaves out: those that can't be used
// in containers and aren't shared.
func deviceLines(nodes []*pb.Node) (rows []deviceLine, unusable []string) {
	// The row of each share that waits for its device. A share that follows
	// its device, made on a node that is gone, is in every node's devices,
	// and is one row, of no node.
	waiting := map[string]int{}
	for _, n := range nodes {
		left := 0
		for _, d := range n.GetDevices() {
			device := d.GetDevice()
			if d.GetShare() == "" && device.GetRefused() != "" {
				left++
				continue
			}
			row := deviceLine{node: n.GetName(), share: d.GetShare(), usedBy: strings.Join(d.GetUsedBy(), ", "), note: d.GetNote()}
			if device != nil {
				row.path = device.GetPath()
				row.what = enumword.Plain(device.GetKind()) + ": " + device.GetName()
			} else if i, ok := waiting[row.share]; ok {
				rows[i].node = ""
				continue
			} else {
				waiting[row.share] = len(rows)
			}
			rows = append(rows, row)
		}
		if left > 0 {
			unusable = append(unusable, fmt.Sprintf("%s: %s can't be used in containers, not listed", devices.Printable(n.GetName()), counted(left, "device", "devices")))
		}
	}
	return rows, unusable
}

// shareDevice is `homestead device share NODE PATH NAME`: it shares the
// device at PATH on a node, as device list gives it, under NAME.
func (c *invocation) shareDevice(args []string) error {
	operands, err := parseArgs(c.out, "device share", args, noFlags)
	if err != nil {
		return err
	}
	if len(operands) != 3 {
		return usageError{errors.New("device share needs its NODE, PATH and NAME")}
	}
	node, path, name := operands[0], operands[1], operands[2]
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	on, err := r.node(node)
	if err != nil {
		return err
	}
	if _, err := r.nodes.ShareDevice(context.Background(), &pb.NodesServiceShareDeviceRequest{NodeId: on.GetId(), Path: path, Name: name}); err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Shared the device at %s on %s as %s.\n", path, devices.Printable(on.GetName()), name)
	return nil
}

// unshareDevice is `homestead device unshare NAME`: it ends a device's share.
func (c *invocation) unshareDevice(args []string) error {
	name, err := c.parse("device unshare", args, Operand{Name: "NAME"}, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	if _, err := r.nodes.UnshareDevice(context.Background(), &pb.NodesServiceUnshareDeviceRequest{Name: name}); err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Stopped sharing %s: the containers that name it stop.\n", name)
	return nil
}
