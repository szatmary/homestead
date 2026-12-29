package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/named"
)

const (
	defaultLines = 100
	maxLines     = 1000
)

// lineCount returns how many lines a tool gives that was asked for lines, 0
// if it was not said.
func lineCount(lines int) (int, error) {
	switch {
	case lines == 0:
		return defaultLines, nil
	case lines < 0 || lines > maxLines:
		return 0, fmt.Errorf("lines is %d, and must be 1 to %d", lines, maxLines)
	}
	return lines, nil
}

func (s *server) addLogTools(m *mcp.Server) {
	add(m, reads("container_logs", "Read the last lines a container printed, oldest first, with what Podman said as it ran it. Secrets are blanked; other values an app prints are not."), s.containerLogs)
}

type containerLogsIn struct {
	Name   string `json:"name" jsonschema:"the container's name"`
	Node   string `json:"node,omitempty" jsonschema:"the name or ID of a node, to read its copy alone; every node's by default"`
	Lines  int    `json:"lines,omitempty" jsonschema:"how many lines: 1 to 1000, 100 by default"`
	Before string `json:"before,omitempty" jsonschema:"give the lines kept from before this time, as an earlier answer's before gave it; only a container with KeepLogs=yes keeps any"`
}

type containerLogsOut struct {
	Note      string   `json:"note"`
	Lines     []logRow `json:"lines"`
	More      bool     `json:"more" jsonschema:"there may be older lines, and before gives them"`
	Before    string   `json:"before,omitempty" jsonschema:"what to send as before for the older lines"`
	Truncated string   `json:"truncated,omitempty" jsonschema:"what was left out to keep the answer short"`
}

type logRow struct {
	Time  string `json:"time,omitempty"`
	Node  string `json:"node"`
	Text  string `json:"text,omitempty"`
	Event string `json:"event,omitempty" jsonschema:"something that happened between two lines, in place of a text"`
}

// logEvents are the words for the marks of a log.
var logEvents = map[pb.LogMark]string{
	pb.LogMark_LOG_MARK_RESTARTED:       "the container was started again",
	pb.LogMark_LOG_MARK_SKIPPED:         "lines may be missing here",
	pb.LogMark_LOG_MARK_SECRETS_UNKNOWN: "lines are withheld: the secrets they may hold can't be blanked now",
	pb.LogMark_LOG_MARK_NODE_OFFLINE:    "the node is offline",
}

func (s *server) containerLogs(ctx context.Context, in containerLogsIn) (containerLogsOut, error) {
	count, err := lineCount(in.Lines)
	if err != nil {
		return containerLogsOut{}, err
	}
	req := &pb.WorkloadsServiceLogsRequest{Name: in.Name, Tail: uint32(count)}
	if in.Before != "" {
		before, err := time.Parse(time.RFC3339Nano, in.Before)
		if err != nil {
			return containerLogsOut{}, fmt.Errorf("before is %q, and must be a time as 2026-01-31T12:00:00Z", in.Before)
		}
		req.Before = timestamppb.New(before)
	}
	nodes, err := s.allNodes(ctx)
	if err != nil {
		return containerLogsOut{}, err
	}
	if in.Node != "" {
		node, err := named.Pick("node", nodes, in.Node)
		if err != nil {
			return containerLogsOut{}, err
		}
		id := node.GetId()
		req.NodeId = &id
	}
	lines, more, err := s.readLogs(ctx, req)
	if err != nil {
		return containerLogsOut{}, err
	}

	names := map[string]string{}
	for _, n := range nodes {
		names[n.GetId()] = n.GetName()
	}
	rows := make([]logRow, len(lines))
	for i, l := range lines {
		if rows[i], err = logRowOf(l, names); err != nil {
			return containerLogsOut{}, err
		}
	}
	left := room(resultLimit)
	kept := fitNewest(&left, rows)
	cut := len(rows) - len(kept)
	if cut > 0 && !more && in.Before == "" {
		// before gives only lines that are kept, and these may not be.
		w, err := s.container(ctx, in.Name)
		if err != nil {
			return containerLogsOut{}, err
		}
		if !w.GetFields().GetKeepLogs() {
			out := containerLogsOut{Note: readNote, Lines: kept, Truncated: shortened("newest", len(kept), len(rows), "lines")}
			out.Truncated += fmt.Sprintf(" before can't give the others, as %s doesn't keep its logs (KeepLogs=yes).", in.Name)
			if slices.ContainsFunc(lines, func(l *pb.LogLine) bool { return l.GetNodeId() != lines[0].GetNodeId() }) {
				out.Truncated += " Give node to read one node's lines alone."
			}
			return out, nil
		}
	}
	// The next answer, of the lines before the oldest time here, would skip
	// what was cut of that time: leave the rest of it to that answer too,
	// unless that is all there is.
	if cut > 0 && !timeOf(lines[cut-1]).IsZero() {
		sameTime := func(l *pb.LogLine) bool { return timeOf(l).Equal(timeOf(lines[cut-1])) }
		same := len(lines) - 1
		for same >= cut && !sameTime(lines[same]) {
			same--
		}
		if same >= cut && same+1 < len(lines) {
			kept, cut = kept[same+1-cut:], same+1
		}
	}
	out := containerLogsOut{Note: readNote, Lines: kept, More: more || cut > 0, Truncated: shortened("newest", len(kept), len(rows), "lines")}
	if out.More {
		out.Before = oldest(lines[cut:])
	}
	return out, nil
}

// readLogs returns the lines that Logs gives for req, which doesn't follow
// them, so that the stream ends, and whether there may be older ones.
func (s *server) readLogs(ctx context.Context, req *pb.WorkloadsServiceLogsRequest) (lines []*pb.LogLine, more bool, err error) {
	stream, err := s.workloads.Logs(ctx, req)
	if err != nil {
		return nil, false, err
	}
	defer func() { err = errors.Join(err, stream.Close()) }()
	for {
		msg, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return lines, more, nil
		}
		if err != nil {
			return nil, false, err
		}
		lines = append(lines, msg.GetLines()...)
		more = more || msg.GetMore()
	}
}

// logRowOf returns l as an answer gives it. names are the nodes' names by
// ID; a node that is none of them, as one removed, goes by its ID.
func logRowOf(l *pb.LogLine, names map[string]string) (logRow, error) {
	row := logRow{Node: names[l.GetNodeId()], Text: cleanLine(l.GetText())}
	if row.Node == "" {
		row.Node = l.GetNodeId()
	}
	if t := timeOf(l); !t.IsZero() {
		row.Time = t.Format("2006-01-02T15:04:05.000Z07:00")
	}
	if mark := l.GetMark(); mark != pb.LogMark_LOG_MARK_UNSPECIFIED {
		event, ok := logEvents[mark]
		if !ok {
			return logRow{}, fmt.Errorf("the log has the mark %v, which this version of Homestead doesn't know: update it", mark)
		}
		row.Event = event
	}
	return row, nil
}

// timeOf returns the time of l, or the zero time for a line with none.
func timeOf(l *pb.LogLine) time.Time {
	if l.GetTime() == nil {
		return time.Time{}
	}
	return l.GetTime().AsTime()
}

// oldest returns the oldest time in lines, exactly, or "" if none has one.
func oldest(lines []*pb.LogLine) string {
	var first time.Time
	for _, l := range lines {
		if t := timeOf(l); !t.IsZero() && (first.IsZero() || t.Before(first)) {
			first = t
		}
	}
	if first.IsZero() {
		return ""
	}
	return first.Format(time.RFC3339Nano)
}
