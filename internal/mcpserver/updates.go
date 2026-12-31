package mcpserver

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/enumword"
)

func (s *server) addUpdateTools(m *mcp.Server) {
	add(m, reads("get_update", "Show whether there is a newer release of Homestead itself, as the last check found it, and how the last update of the nodes to one went. check_update looks for a newer one now."), s.getUpdate)
}

func (s *server) addUpdateWriteTools(m *mcp.Server) {
	add(m, writes("check_update", "Look now for a newer release of Homestead itself, at github.com. It installs nothing.", hints{again: true, outside: true}), s.checkUpdate)
	add(m, writes("start_update", "Update Homestead itself on every node, one at a time. Containers keep running, but each node's daemon restarts, so calls may fail for a while. Nothing brings the old release back. It returns as the update begins: get_update shows how it goes. The first node that fails stops it, and start_update then tries again. Ask the person first.", hints{destroys: true, outside: true, person: true}), s.startUpdate)
	add(m, writes("stop_update", "Have an update of Homestead begin no further node, one it waits for because it is off included. The node being updated finishes.", hints{destroys: true, again: true}), s.stopUpdate)
}

type updateOut struct {
	Summary    string     `json:"summary,omitempty" jsonschema:"what there is to say, on one line; unset when no newer release is known"`
	Newest     string     `json:"newest,omitempty" jsonschema:"the newest release the last check found; unset if none was made since the leader changed"`
	Checked    string     `json:"checked,omitempty" jsonschema:"when that check was"`
	CheckError string     `json:"check_error,omitempty" jsonschema:"why the last check failed"`
	Offer      string     `json:"offer,omitempty" jsonschema:"the release that start_update would install now; unset for a login that only reads"`
	Blocked    string     `json:"blocked,omitempty" jsonschema:"why start_update would be refused though there is a release to install"`
	Update     *updateRow `json:"update,omitempty" jsonschema:"the last update that was started"`
	Truncated  string     `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

type updateRow struct {
	Version string          `json:"version" jsonschema:"the release it updates the nodes to"`
	State   string          `json:"state" jsonschema:"running, stopped or done"`
	Started string          `json:"started"`
	Nodes   []updateNodeRow `json:"nodes"`
}

type updateNodeRow struct {
	Node  string `json:"node"`
	Runs  string `json:"runs,omitempty" jsonschema:"the release it runs, as it last said"`
	State string `json:"state" jsonschema:"waiting, installing, done, off or failed, and why"`
}

func updateOutOf(status *pb.UpdateStatus) updateOut {
	out := updateOut{
		Summary: cleanLine(status.GetSummary()), Newest: cleanLine(status.GetNewest()), Checked: when(status.GetChecked()),
		CheckError: cleanLine(status.GetCheckError()), Offer: cleanLine(status.GetOffer()), Blocked: cleanLine(status.GetBlocked()),
	}
	if u := status.GetUpdate(); u != nil {
		rows := make([]updateNodeRow, len(u.GetNodes()))
		for i, n := range u.GetNodes() {
			rows[i] = updateNodeRow{Node: cleanLine(n.GetName()), Runs: nodeWords(n.GetVersion()), State: cleanLine(n.GetSummary())}
		}
		left := room(resultLimit)
		out.Update = &updateRow{Version: cleanLine(u.GetVersion()), State: enumword.Plain(u.GetState()), Started: when(u.GetStarted()), Nodes: fitFirst(&left, rows)}
		out.Truncated = shortened("first", len(out.Update.Nodes), len(rows), "nodes")
	}
	return out
}

// updateError is err, of a call of UpdatesService, as the assistant is told
// it, for a leader of a release that has no such service.
func updateError(err error) error {
	if connect.CodeOf(err) == connect.CodeUnimplemented {
		return errors.New("the node that leads runs a release that can't update itself yet: a person has to run the installer on every node once")
	}
	return err
}

func (s *server) getUpdate(ctx context.Context, _ struct{}) (updateOut, error) {
	resp, err := s.updates.Status(ctx, &pb.UpdatesServiceStatusRequest{})
	if err != nil {
		return updateOut{}, updateError(err)
	}
	return updateOutOf(resp.GetStatus()), nil
}

func (s *server) checkUpdate(ctx context.Context, _ struct{}) (updateOut, error) {
	resp, err := s.updates.Check(ctx, &pb.UpdatesServiceCheckRequest{})
	if err != nil {
		return updateOut{}, updateError(err)
	}
	return updateOutOf(resp.GetStatus()), nil
}

type startUpdateIn struct {
	Version string `json:"version,omitempty" jsonschema:"the release to install, as v0.2.0; by default the newest"`
}

func (s *server) startUpdate(ctx context.Context, in startUpdateIn) (updateOut, error) {
	resp, err := s.updates.Start(ctx, &pb.UpdatesServiceStartRequest{Version: in.Version})
	switch {
	case connect.CodeOf(err) == connect.CodeInvalidArgument: // the API's words repeat the argument, which may be anything
		return updateOut{}, errors.New("version isn't one of a release, as v0.2.0")
	case err != nil:
		return updateOut{}, updateError(err)
	}
	return updateOutOf(resp.GetStatus()), nil
}

func (s *server) stopUpdate(ctx context.Context, _ struct{}) (updateOut, error) {
	resp, err := s.updates.Stop(ctx, &pb.UpdatesServiceStopRequest{})
	if err != nil {
		return updateOut{}, updateError(err)
	}
	return updateOutOf(resp.GetStatus()), nil
}
