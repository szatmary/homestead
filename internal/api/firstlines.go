package api

import (
	"cmp"
	"hash/maphash"
	"slices"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// firstLines gathers the first lines of a stream, of each node its last
// tail lines, until every node has given its own, and fills them up from the
// kept ones (fill).
type firstLines struct {
	tail     int
	waiting  map[uuid.UUID]bool          // the nodes that haven't given all of theirs
	silent   map[uuid.UUID]bool          // the nodes that haven't answered: they may still give the lines that are kept
	lines    map[uuid.UUID][]*pb.LogLine // what the nodes gave
	kept     []*pb.LogLine               // what fill added: kept lines the nodes gave none of, by time
	keptMore bool                        // older lines are kept than fill read
	anyKept  bool                        // fill read a line, added or not
}

func newFirstLines(tail int) *firstLines {
	return &firstLines{tail: tail, waiting: map[uuid.UUID]bool{}, silent: map[uuid.UUID]bool{}, lines: map[uuid.UUID][]*pb.LogLine{}}
}

func (f *firstLines) wait(node uuid.UUID) { f.waiting[node], f.silent[node] = true, true }

func (f *firstLines) leave(node uuid.UUID) {
	delete(f.waiting, node)
	delete(f.silent, node)
}

func (f *firstLines) add(got nodeLines) {
	f.lines[got.node] = lastLines(append(f.lines[got.node], got.lines...), f.tail)
	if got.allFirst {
		delete(f.waiting, got.node)
	}
	if !got.silent {
		delete(f.silent, got.node)
	}
}

// fill adds kept lines, which read gives a page of, the newest before a
// time, until there are tail lines, or no more are kept. Of a node that gave
// lines of the app's, it adds none from after the oldest of them, nor any
// that the node gave; of any other, all but the Podman lines it gave.
// Podman's lines are told by their texts, the newest first, as a node gives
// them no time.
func (f *firstLines) fill(read func(before *timestamppb.Timestamp) (*pb.LogReadResponse, error)) error {
	type given struct {
		oldest time.Time // the oldest of its app's lines; zero if it gave none
		texts  map[string]int
		podman map[string]int
	}
	nodes := map[string]*given{}
	for node, lines := range f.lines {
		g := &given{oldest: oldestApp(lines), texts: map[string]int{}, podman: map[string]int{}}
		for _, l := range lines {
			switch {
			case l.GetSource() == pb.LogSource_LOG_SOURCE_PODMAN:
				g.podman[l.GetText()]++
			case l.Time != nil && l.Time.AsTime().Equal(g.oldest):
				g.texts[l.GetText()]++
			}
		}
		nodes[node.String()] = g
	}
	held := func(l *pb.LogLine) bool {
		g := nodes[l.GetNodeId()]
		switch {
		case g == nil:
			return false
		case !g.oldest.IsZero() && l.GetTime().AsTime().After(g.oldest):
			return true
		case l.GetSource() == pb.LogSource_LOG_SOURCE_PODMAN:
			return take(g.podman, l.GetText())
		}
		return l.GetSource() == pb.LogSource_LOG_SOURCE_APP && l.GetTime().AsTime().Equal(g.oldest) && take(g.texts, l.GetText())
	}
	var before *timestamppb.Timestamp
	for {
		page, err := read(before)
		if err != nil {
			return err
		}
		f.keptMore = page.GetMore()
		if len(page.GetLines()) == 0 {
			return nil
		}
		f.anyKept = true
		before = page.GetLines()[0].GetTime()
		var added []*pb.LogLine
		for _, l := range slices.Backward(page.GetLines()) {
			if !held(l) {
				added = append(added, l)
			}
		}
		slices.Reverse(added)
		f.kept = append(added, f.kept...)
		if !page.GetMore() {
			return nil
		}
		// Only from the page's oldest time on is no line missing.
		n := 0
		for _, l := range f.byTime() {
			if l.line.GetMark() == pb.LogMark_LOG_MARK_UNSPECIFIED && !l.at.Before(before.AsTime()) {
				n++
			}
		}
		if n >= f.tail {
			return nil
		}
	}
}

// take takes one of key from counts, if it has any.
func take[K comparable](counts map[K]int, key K) bool {
	if counts[key] == 0 {
		return false
	}
	if counts[key]--; counts[key] == 0 {
		delete(counts, key)
	}
	return true
}

// oldestApp is the oldest time of the app's lines in lines; zero if there is
// none.
func oldestApp(lines []*pb.LogLine) (oldest time.Time) {
	for _, l := range lines {
		if at := l.GetTime().AsTime(); l.GetSource() == pb.LogSource_LOG_SOURCE_APP && (oldest.IsZero() || at.Before(oldest)) {
			oldest = at
		}
	}
	return oldest
}

// onlyOffline is whether lines, a node's, are no more than the mark that it
// is offline.
func onlyOffline(lines []*pb.LogLine) bool {
	return len(lines) == 1 && lines[0].GetMark() == pb.LogMark_LOG_MARK_NODE_OFFLINE
}

type timedLine struct {
	line *pb.LogLine
	at   time.Time
}

// byTime returns the lines by time, each node's in the order it gave them,
// after its kept ones: a line or a mark with no time goes with the node's
// next line that has one, and after every line if there is none. The mark of
// a node that is offline, and gave nothing, isn't among them.
func (f *firstLines) byTime() []timedLine {
	byNode := map[string][]*pb.LogLine{}
	for _, l := range f.kept {
		byNode[l.GetNodeId()] = append(byNode[l.GetNodeId()], l)
	}
	for node, lines := range f.lines {
		if !onlyOffline(lines) {
			byNode[node.String()] = append(byNode[node.String()], lines...)
		}
	}
	var all []timedLine
	for _, lines := range byNode {
		own := make([]timedLine, len(lines))
		next := time.Unix(1<<40, 0) // after any line
		for i, line := range slices.Backward(lines) {
			// A clock set back doesn't change a node's order.
			if t := line.GetTime(); t != nil && t.AsTime().Before(next) {
				next = t.AsTime()
			}
			own[i] = timedLine{line, next}
		}
		all = append(all, own...)
	}
	// Of equal times, by node: the order is the same at each call.
	slices.SortStableFunc(all, func(a, b timedLine) int {
		return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.line.GetNodeId(), b.line.GetNodeId()))
	})
	return all
}

// merged returns the last tail of the lines, by time (byTime), with the mark
// of a node that is offline before the first of its lines, or after all; and
// whether older ones are kept. If any are kept, every line of the oldest
// one's time is there too, since a call for those before it gives none of
// them.
func (f *firstLines) merged() (lines []*pb.LogLine, more bool) {
	all := f.byTime()
	for _, l := range all {
		lines = append(lines, l.line)
	}
	first := len(all) - len(lastLines(lines, f.tail))
	for f.anyKept && first > 0 && first < len(all) && all[first-1].at.Equal(all[first].at) {
		first--
	}
	lines = lines[first:]
	var offline []*pb.LogLine
	for _, own := range f.lines {
		if onlyOffline(own) {
			offline = append(offline, own[0])
		}
	}
	slices.SortFunc(offline, func(a, b *pb.LogLine) int { return cmp.Compare(a.GetNodeId(), b.GetNodeId()) })
	for _, mark := range offline {
		at := slices.IndexFunc(lines, func(l *pb.LogLine) bool { return l.GetNodeId() == mark.GetNodeId() })
		if at < 0 {
			at = len(lines)
		}
		lines = slices.Insert(lines, at, mark)
	}
	return lines, f.keptMore || f.anyKept && first > 0
}

// lastLines returns the last n lines of lines, and the marks among them and
// after them.
func lastLines(lines []*pb.LogLine, n int) []*pb.LogLine {
	for i, line := range slices.Backward(lines) {
		if line.GetMark() != pb.LogMark_LOG_MARK_UNSPECIFIED {
			continue
		}
		if n--; n == 0 {
			return lines[i:]
		}
	}
	return lines
}

// keptShown is what a stream has sent of the kept lines that their nodes may
// still give: those of the nodes that gave no line of the app's before. It
// has each such node, and no line's text.
type keptShown struct {
	seed  maphash.Seed
	nodes map[uuid.UUID]*nodeShown
}

type nodeShown struct {
	app map[appLineID]int // the app's lines
	// Until the node, which hadn't answered, has given its first lines:
	podman map[uint64]int // Podman's lines, by their texts' hashes
	oldest time.Time      // the first line sent, if older ones are kept: a call with before gives those
}

type appLineID struct {
	at   int64
	text uint64
}

// keptShown returns what sent, the first lines, which more goes with, has of
// such lines.
func (f *firstLines) keptShown(sent []*pb.LogLine, more bool) keptShown {
	k := keptShown{seed: maphash.MakeSeed(), nodes: map[uuid.UUID]*nodeShown{}}
	var oldest time.Time
	if more && len(f.kept) > 0 {
		for _, l := range sent {
			if at := l.GetTime(); at != nil && (oldest.IsZero() || at.AsTime().Before(oldest)) {
				oldest = at.AsTime()
			}
		}
	}
	for node := range f.silent {
		k.nodes[node] = &nodeShown{app: map[appLineID]int{}, podman: map[uint64]int{}, oldest: oldest}
	}
	for node, lines := range f.lines {
		if k.nodes[node] == nil && oldestApp(lines).IsZero() {
			k.nodes[node] = &nodeShown{app: map[appLineID]int{}}
		}
	}
	byID := make(map[string]*nodeShown, len(k.nodes))
	for node, n := range k.nodes {
		byID[node.String()] = n
	}
	for _, l := range sent {
		n := byID[l.GetNodeId()]
		switch {
		case n == nil:
		case l.GetSource() == pb.LogSource_LOG_SOURCE_APP:
			n.app[k.id(l)]++
		case l.GetSource() == pb.LogSource_LOG_SOURCE_PODMAN && n.podman != nil:
			n.podman[maphash.String(k.seed, l.GetText())]++
		}
	}
	return k
}

func (k keptShown) id(l *pb.LogLine) appLineID {
	return appLineID{l.GetTime().AsTime().UnixNano(), maphash.String(k.seed, l.GetText())}
}

// unsent returns the lines of got that weren't sent as kept ones, and that
// aren't for a call with before to give.
func (k keptShown) unsent(got nodeLines) []*pb.LogLine {
	n := k.nodes[got.node]
	if n == nil {
		return got.lines
	}
	lines := slices.DeleteFunc(got.lines, func(l *pb.LogLine) bool {
		switch l.GetSource() {
		case pb.LogSource_LOG_SOURCE_APP:
			return l.GetTime().AsTime().Before(n.oldest) || take(n.app, k.id(l))
		case pb.LogSource_LOG_SOURCE_PODMAN:
			return take(n.podman, maphash.String(k.seed, l.GetText()))
		}
		return false
	})
	if got.allFirst && !got.silent {
		n.podman, n.oldest = nil, time.Time{}
	}
	return lines
}
