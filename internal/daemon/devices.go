package daemon

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/placement"
)

// sampleDevices reads this node's devices (readDevices) at once, and then
// every nodeinfo.SampleInterval, until ctx ends.
func (c *Core) sampleDevices(ctx context.Context) error {
	c.readDevices(ctx)
	tick := c.cfg.Clock.NewTicker(nodeinfo.SampleInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C():
		}
		c.readDevices(ctx)
	}
}

// readDevices reads this node's devices from its engine, and keeps them for
// the heartbeats. A read that fails keeps the last list, and is logged when
// the reads start failing, or fail in a new way, and when they work again.
func (c *Core) readDevices(ctx context.Context) {
	list, err := c.cfg.Engine.Devices(ctx)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		c.deviceReads.Failed(struct{}{}, "reading this node's devices failed", err)
		return
	}
	c.deviceReads.Recovered(struct{}{}, "reading this node's devices works again")
	c.deviceMu.Lock()
	defer c.deviceMu.Unlock()
	c.deviceList = list
}

// latestDevices returns this node's devices, as its latest read that worked
// found them: none before the first.
func (c *Core) latestDevices() []devices.Device {
	c.deviceMu.Lock()
	defer c.deviceMu.Unlock()
	return slices.Clone(c.deviceList)
}

// deviceListings returns the devices of each of nodes that the placer places
// by: this node's own, and the latest report of each peer that is connected,
// or has been disconnected for less than placement.MoveAfter, marked so. A
// peer not heard from lists nothing.
func (c *Core) deviceListings(nodes []placement.Node) []devices.Listing {
	var ls []devices.Listing
	for _, n := range nodes {
		switch {
		case n.ID == c.id.ID:
			ls = append(ls, devices.Listing{Node: n.ID, Connected: true, Devices: c.latestDevices()})
		case n.Connected || n.DisconnectedFor < placement.MoveAfter:
			if p, heard := c.table.Peer(n.ID); heard {
				ls = append(ls, devices.Listing{Node: n.ID, Connected: n.Connected, Devices: p.Devices})
			}
		}
	}
	return ls
}

// placementDevices returns the devices that a container whose file names
// names in Device= is placed by, in order: each share, shares by name, with
// the node of the one device in ls it matches (devices.Locate), or why it
// waits: no share has the name, it matches no device, or it matches more
// than one, whose nodes label names.
func placementDevices(names []string, shares map[string]devices.Share, ls []devices.Listing, label func(uuid.UUID) string) []placement.Device {
	var out []placement.Device
	for _, name := range names {
		s, ok := shares[name]
		if !ok {
			out = append(out, placement.Device{Share: name, Waiting: fmt.Sprintf("no device is shared as %s", name)})
			continue
		}
		d := placement.Device{Share: name, Many: s.Many}
		switch where := devices.Locate(s, ls); len(where) {
		case 0:
			d.Waiting = fmt.Sprintf("waiting for the device %s", name)
		case 1:
			d.Node = where[0]
		default:
			d.Waiting = fmt.Sprintf("%s matches %d devices: %s", name, len(where), nodeNames(where, label))
		}
		out = append(out, d)
	}
	return out
}

// nodeNames names the nodes ids, each once, sorted, as label names them.
func nodeNames(ids []uuid.UUID, label func(uuid.UUID) string) string {
	var names []string
	for _, id := range ids {
		names = append(names, label(id))
	}
	slices.Sort(names)
	return strings.Join(slices.Compact(names), ", ")
}
