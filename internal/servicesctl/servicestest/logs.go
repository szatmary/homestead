package servicestest

import (
	"cmp"
	"context"
	"slices"
	"sync"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
)

// logPage is the most lines a Logs' Read gives, but for those of its oldest
// time, as the services' does.
const logPage = 500

// Logs is the services' LogService in memory: each owner's lines, by the
// node they are from. It is safe to use from several goroutines at once.
type Logs struct {
	mu      sync.Mutex
	owners  []*ownerLines
	appends int  // the calls of Append
	away    bool // SetAway
	mute    bool // LoseNextAnswer
}

type ownerLines struct {
	owner *pb.LogOwner
	lines []*pb.LogLine // as they were appended, with their nodes
}

var _ pbconnect.LogServiceHandler = (*Logs)(nil)

func (l *Logs) find(owner *pb.LogOwner) int {
	return slices.IndexFunc(l.owners, func(o *ownerLines) bool { return proto.Equal(o.owner, owner) })
}

func (l *Logs) Append(_ context.Context, req *pb.LogAppendRequest) (*pb.LogAppendResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.appends++
	if l.away {
		return nil, notHere()
	}
	i := l.find(req.GetOwner())
	if i < 0 {
		i = len(l.owners)
		l.owners = append(l.owners, &ownerLines{owner: req.GetOwner()})
	}
	o := l.owners[i]
	var lines []*pb.LogLine
	for _, line := range req.GetLines() {
		if line.GetTime() == nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, "servicestest: a line has no time")
		}
		line = proto.CloneOf(line)
		line.NodeId = req.GetNodeId()
		lines = append(lines, line)
	}
	if req.GetAgain() {
		last := slices.DeleteFunc(slices.Clone(o.lines), func(line *pb.LogLine) bool { return line.GetNodeId() != req.GetNodeId() })
		for n := min(len(last), len(lines)); n > 0; n-- {
			if slices.EqualFunc(last[len(last)-n:], lines[:n], func(a, b *pb.LogLine) bool { return proto.Equal(a, b) }) {
				lines = lines[n:]
				break
			}
		}
	}
	o.lines = append(o.lines, lines...)
	if l.mute {
		l.mute = false
		return nil, notHere()
	}
	return &pb.LogAppendResponse{}, nil
}

func (l *Logs) Read(_ context.Context, req *pb.LogReadRequest) (*pb.LogReadResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.away {
		return nil, notHere()
	}
	resp := &pb.LogReadResponse{}
	i := l.find(req.GetOwner())
	if i < 0 {
		return resp, nil
	}
	at := func(line *pb.LogLine) int64 { return line.GetTime().AsTime().UnixNano() }
	for _, line := range l.owners[i].lines {
		if (req.NodeId == nil || line.GetNodeId() == req.GetNodeId()) && (req.Before == nil || at(line) < req.GetBefore().AsTime().UnixNano()) {
			resp.Lines = append(resp.Lines, line)
		}
	}
	slices.SortStableFunc(resp.Lines, func(a, b *pb.LogLine) int {
		return cmp.Or(cmp.Compare(at(a), at(b)), cmp.Compare(a.GetNodeId(), b.GetNodeId()))
	})
	first := max(0, len(resp.Lines)-logPage)
	for first > 0 && at(resp.Lines[first-1]) == at(resp.Lines[first]) {
		first--
	}
	resp.Lines, resp.More = resp.Lines[first:], first > 0
	return resp, nil
}

func (l *Logs) List(context.Context, *pb.LogListRequest) (*pb.LogListResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.away {
		return nil, notHere()
	}
	return &pb.LogListResponse{Owners: l.names()}, nil
}

func (l *Logs) Delete(_ context.Context, req *pb.LogDeleteRequest) (*pb.LogDeleteResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.away {
		return nil, notHere()
	}
	if i := l.find(req.GetOwner()); i >= 0 {
		l.owners = slices.Delete(l.owners, i, i+1)
	}
	return &pb.LogDeleteResponse{}, nil
}

func notHere() error {
	return connect.NewError(connect.CodeUnavailable, "servicestest: this node's copy of the kept logs isn't in charge")
}

// SetAway has every call refused from now on, or no longer, as by services
// whose copy of the logs' folder isn't in charge.
func (l *Logs) SetAway(away bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.away = away
}

// LoseNextAnswer has the next Append keep its lines, but answer as if it
// hadn't.
func (l *Logs) LoseNextAnswer() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.mute = true
}

// Lines returns the lines kept of the containers called name, as they were
// appended.
func (l *Logs) Lines(name string) []*pb.LogLine {
	l.mu.Lock()
	defer l.mu.Unlock()
	var lines []*pb.LogLine
	for _, o := range l.owners {
		if o.owner.GetContainer() == name {
			lines = append(lines, o.lines...)
		}
	}
	return lines
}

// Owners returns the owners that lines are kept of.
func (l *Logs) Owners() []*pb.LogOwner {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.names()
}

func (l *Logs) names() []*pb.LogOwner {
	var owners []*pb.LogOwner
	for _, o := range l.owners {
		owners = append(owners, o.owner)
	}
	return owners
}

// Appends returns how many times Append was called.
func (l *Logs) Appends() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.appends
}
