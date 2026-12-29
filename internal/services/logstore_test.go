package services

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
)

// logStart is when the first line of a test's logs was written.
var logStart = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

// app1 is the owner of the logs of a test's container.
var app1 = &pb.LogOwner{Container: "app1", Created: timestamppb.New(logStart.Add(-time.Hour))}

// logFolder is the logs' Cluster folder, as SetClusterFolders names it, as
// kvFolder names the KV's.
func logFolder(owner uuid.UUID, generation uint64, copies ...uuid.UUID) *pb.ServicesClusterFolder {
	return &pb.ServicesClusterFolder{
		Container: records.LogsName, Path: records.LogsFolder,
		ShareId: records.ClusterShareID(records.LogsName, records.LogsFolder).String(),
		Owner:   owner.String(), Generation: generation, Copies: ids(copies),
		Created: timestamppb.New(records.LogsCreated),
	}
}

// logService is a client of n's LogService, as its daemon calls it.
func (n *testNode) logService() pbconnect.LogServiceClient {
	return pbconnect.NewLogServiceClient(connect.NewClient(connecthttp.NewTransport(testPortClient(), n.addr)))
}

// startLogs starts one node's services, its copy of the logs' folder in
// charge, and returns it and a client of its LogService once it answers.
func startLogs(t *testing.T) (*testNode, pbconnect.LogServiceClient) {
	t.Helper()
	a := newTestNodes().start(t, uuid.New(), t.TempDir())
	a.setClusterFolders(t, logFolder(a.id, 1, a.id))
	logs := a.logService()
	eventually(t, "the logs are served", func() bool {
		_, err := logs.List(t.Context(), &pb.LogListRequest{})
		if err != nil && connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatal(err)
		}
		return err == nil
	})
	return a, logs
}

// logLine is an app's line of text, written ms after logStart.
func logLine(ms int, text string) *pb.LogLine {
	return &pb.LogLine{
		Source: pb.LogSource_LOG_SOURCE_APP, Text: text,
		Time: timestamppb.New(logStart.Add(time.Duration(ms) * time.Millisecond)),
	}
}

// appendLines appends lines of owner from node, which must work.
func appendLines(t *testing.T, logs pbconnect.LogServiceClient, owner *pb.LogOwner, node uuid.UUID, lines ...*pb.LogLine) {
	t.Helper()
	if _, err := logs.Append(t.Context(), &pb.LogAppendRequest{Owner: owner, NodeId: node.String(), Lines: lines}); err != nil {
		t.Fatalf("Append: %v", err)
	}
}

// read reads owner's lines, which must work.
func read(t *testing.T, logs pbconnect.LogServiceClient, req *pb.LogReadRequest) *pb.LogReadResponse {
	t.Helper()
	resp, err := logs.Read(t.Context(), req)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	return resp
}

func texts(lines []*pb.LogLine) []string {
	var out []string
	for _, l := range lines {
		out = append(out, l.GetText())
	}
	return out
}

// logDir is where a's copy keeps owner's lines.
func (n *testNode) logDir(owner *pb.LogOwner) string {
	return filepath.Join(nodefiles.ClusterFolder(n.dir, records.LogsName, records.LogsFolder),
		owner.GetContainer(), strconv.FormatInt(owner.GetCreated().AsTime().UnixNano(), 10))
}

// logFiles is the files of owner's lines in a's copy, and their bytes.
func (n *testNode) logFiles(t *testing.T, owner *pb.LogOwner) (files []string, bytes int64) {
	t.Helper()
	err := filepath.WalkDir(n.logDir(owner), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		files, bytes = append(files, path), bytes+fi.Size()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files, bytes
}

// Lines sent again, as after an answer that got lost, aren't kept twice:
// neither all of them, nor the first of more. Without again, lines the same
// as the last are kept, as an app may print one twice at one time.
func TestLogAppendAgain(t *testing.T) {
	_, logs := startLogs(t)
	node, other := uuid.New(), uuid.New()
	again := func(lines ...*pb.LogLine) {
		t.Helper()
		if _, err := logs.Append(t.Context(), &pb.LogAppendRequest{Owner: app1, NodeId: node.String(), Lines: lines, Again: true}); err != nil {
			t.Fatal(err)
		}
	}
	want := func(want ...string) {
		t.Helper()
		if got := texts(read(t, logs, &pb.LogReadRequest{Owner: app1, NodeId: new(node.String())}).GetLines()); !slices.Equal(got, want) {
			t.Fatalf("Read = %q, want %q", got, want)
		}
	}
	appendLines(t, logs, app1, other, logLine(10, "one"), logLine(20, "two"))
	again(logLine(10, "one"), logLine(20, "two"))
	want("one", "two")
	again(logLine(10, "one"), logLine(20, "two"))
	want("one", "two")
	again(logLine(20, "two"), logLine(30, "three"))
	want("one", "two", "three")
	again(logLine(40, "three"))
	want("one", "two", "three", "three")
	appendLines(t, logs, app1, node, logLine(40, "three"))
	want("one", "two", "three", "three", "three")

	// The last lines may be in two files.
	app2 := &pb.LogOwner{Container: "app2", Created: app1.GetCreated()}
	big := strings.Repeat("x", 1<<20)
	batch := []*pb.LogLine{logLine(50, big), logLine(51, big), logLine(52, big)}
	appendLines(t, logs, app2, node, batch...)
	last := []*pb.LogLine{logLine(53, big), logLine(54, "after")}
	appendLines(t, logs, app2, node, last...)
	if _, err := logs.Append(t.Context(), &pb.LogAppendRequest{Owner: app2, NodeId: node.String(), Lines: last, Again: true}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, logs, &pb.LogReadRequest{Owner: app2}).GetLines(); len(got) != 1 || got[0].GetText() != "after" {
		t.Errorf("the newest page has %d lines, want one: after, kept once", len(got))
	}
}

// Lines of two nodes are read merged by their times, the oldest first, each
// with its node; or those of one node alone.
func TestLogAppendRead(t *testing.T) {
	_, logs := startLogs(t)
	nodeA, nodeB := uuid.New(), uuid.New()
	mark := &pb.LogLine{Mark: pb.LogMark_LOG_MARK_RESTARTED, Time: timestamppb.New(logStart.Add(15 * time.Millisecond))}
	appendLines(t, logs, app1, nodeA, logLine(10, "a1"), mark, logLine(30, "a2"))
	appendLines(t, logs, app1, nodeB, logLine(20, "b1"), logLine(40, "b2"))
	appendLines(t, logs, app1, nodeA, logLine(50, "a3"))

	resp := read(t, logs, &pb.LogReadRequest{Owner: app1})
	if got, want := texts(resp.GetLines()), []string{"a1", "", "b1", "a2", "b2", "a3"}; !slices.Equal(got, want) || resp.GetMore() {
		t.Fatalf("Read = %q, more %t, want %q and no more", got, resp.GetMore(), want)
	}
	want := proto.CloneOf(mark)
	want.NodeId = nodeA.String()
	if got := resp.GetLines()[1]; !proto.Equal(got, want) {
		t.Errorf("the mark read back is %v, want %v", got, want)
	}
	if got := resp.GetLines()[2].GetNodeId(); got != nodeB.String() {
		t.Errorf("b1's node = %q, want %s", got, nodeB)
	}

	one := nodeB.String()
	resp = read(t, logs, &pb.LogReadRequest{Owner: app1, NodeId: &one})
	if got, want := texts(resp.GetLines()), []string{"b1", "b2"}; !slices.Equal(got, want) || resp.GetMore() {
		t.Errorf("Read of one node = %q, more %t, want %q and no more", got, resp.GetMore(), want)
	}

	list, err := logs.List(t.Context(), &pb.LogListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.GetOwners()) != 1 || !proto.Equal(list.GetOwners()[0], app1) {
		t.Errorf("List = %v, want %v alone", list.GetOwners(), app1)
	}
}

// Reading before the oldest line returned pages back through the lines, 500
// at a time, across files, each line once.
func TestLogReadBefore(t *testing.T) {
	a, logs := startLogs(t)
	nodeA, nodeB := uuid.New(), uuid.New()
	pad := strings.Repeat("x", 10_000) // so the lines fill more than one file
	var all []string
	for batch := range 12 {
		var lines []*pb.LogLine
		for i := range 100 {
			n := batch*100 + i
			text := fmt.Sprintf("%04d ", n)
			all = append(all, text)
			if batch%2 == 0 {
				text += pad
			}
			lines = append(lines, logLine(n, text))
		}
		appendLines(t, logs, app1, []uuid.UUID{nodeA, nodeB}[batch/9], lines...)
	}
	if files, _ := a.logFiles(t, app1); len(files) < 3 {
		t.Fatalf("the lines are in %d files, want several", len(files))
	}

	var got []string
	var pages []int
	var more []bool
	req := &pb.LogReadRequest{Owner: app1}
	for len(pages) < 10 {
		resp := read(t, logs, req)
		var page []string
		for _, l := range resp.GetLines() {
			page = append(page, l.GetText()[:5])
		}
		got = append(page, got...)
		pages, more = append(pages, len(page)), append(more, resp.GetMore())
		if !resp.GetMore() {
			break
		}
		req.Before = resp.GetLines()[0].GetTime()
	}
	// The byte limit cuts the pages whose lines are long.
	if !slices.Equal(got, all) {
		t.Fatalf("paging read %d lines, want the %d in order, none twice", len(got), len(all))
	}
	if more[len(more)-1] || slices.Contains(more[:len(more)-1], false) {
		t.Errorf("more = %v of pages %v, want true until the last", more, pages)
	}
}

// A page holds 500 lines: 1,200 are read as 500, 500 and 200.
func TestLogReadPages(t *testing.T) {
	_, logs := startLogs(t)
	node := uuid.New()
	var lines []*pb.LogLine
	for i := range 1200 {
		lines = append(lines, logLine(i, strconv.Itoa(i)))
	}
	appendLines(t, logs, app1, node, lines...)
	req := &pb.LogReadRequest{Owner: app1}
	for i, page := range []struct {
		first, n int
		more     bool
	}{{700, 500, true}, {200, 500, true}, {0, 200, false}} {
		resp := read(t, logs, req)
		if got := texts(resp.GetLines()); !slices.Equal(got, texts(lines[page.first:page.first+page.n])) || resp.GetMore() != page.more {
			t.Fatalf("page %d holds %d lines, more %t, want %d from %d, more %t", i, len(got), resp.GetMore(), page.n, page.first, page.more)
		}
		req.Before = resp.GetLines()[0].GetTime()
	}
}

// A page holds at most 1 MiB of lines, but every line of the oldest time it
// returns, so that none is skipped by reading before that time.
func TestLogReadLimits(t *testing.T) {
	_, logs := startLogs(t)
	node := uuid.New()
	long := strings.Repeat("y", 4096)
	var lines []*pb.LogLine
	for i := range 300 {
		lines = append(lines, logLine(i, long))
	}
	appendLines(t, logs, app1, node, lines...)
	resp := read(t, logs, &pb.LogReadRequest{Owner: app1})
	size := 0
	for _, l := range resp.GetLines() {
		size += proto.Size(l)
	}
	if size > 1<<20 || size < 1<<20-8<<10 || !resp.GetMore() {
		t.Errorf("Read returned %d lines of %d bytes, more %t, want just under 1 MiB, and more", len(resp.GetLines()), size, resp.GetMore())
	}

	same := &pb.LogOwner{Container: "app2", Created: app1.GetCreated()}
	lines = []*pb.LogLine{logLine(0, "older")}
	for i := range 700 {
		lines = append(lines, logLine(1, strconv.Itoa(i)))
	}
	appendLines(t, logs, same, node, lines...)
	resp = read(t, logs, &pb.LogReadRequest{Owner: same})
	if got := texts(resp.GetLines()); !slices.Equal(got, texts(lines[1:])) || !resp.GetMore() {
		t.Errorf("Read of 700 lines of one time returned %d, more %t, want all 700, and more", len(got), resp.GetMore())
	}
}

// Lines stamped earlier than ones kept already, as after a node's clock
// stepped back, are still read in the order of their times.
func TestLogClockSteppedBack(t *testing.T) {
	_, logs := startLogs(t)
	node := uuid.New()
	var later, earlier []*pb.LogLine
	for i := range 600 {
		later = append(later, logLine(10_000+i, "later "+strconv.Itoa(i)))
		earlier = append(earlier, logLine(i, "earlier "+strconv.Itoa(i)))
	}
	appendLines(t, logs, app1, node, later...)
	appendLines(t, logs, app1, node, earlier...)
	resp := read(t, logs, &pb.LogReadRequest{Owner: app1})
	if got := texts(resp.GetLines()); !slices.Equal(got, texts(later[100:])) {
		t.Errorf("Read = %d lines from %q, want the newest 500", len(got), got[0])
	}
	resp = read(t, logs, &pb.LogReadRequest{Owner: app1, Before: later[0].GetTime()})
	if got := texts(resp.GetLines()); !slices.Equal(got, texts(earlier[100:])) {
		t.Errorf("Read before them = %d lines, want the newest 500 of the earlier", len(got))
	}
}

// An owner keeps at most 100 MiB: the oldest lines go.
func TestLogCap(t *testing.T) {
	a, logs := startLogs(t)
	node := uuid.New()
	text := strings.Repeat("z", 4096)
	const perCall = 256 // just over 1 MiB of text
	for call := range 101 {
		var lines []*pb.LogLine
		for i := range perCall {
			lines = append(lines, logLine(call*perCall+i, text))
		}
		appendLines(t, logs, app1, node, lines...)
	}
	files, size := a.logFiles(t, app1)
	if size > 100<<20 || size < 90<<20 {
		t.Errorf("101 MiB of lines are kept as %d bytes in %d files, want at most 100 MiB, and no more gone than needed", size, len(files))
	}
	for _, f := range files {
		if fi, err := os.Stat(f); err != nil || fi.Size() > 4<<20+8<<10 {
			t.Errorf("%s holds %d bytes, %v, want a new file past 4 MiB", f, fi.Size(), err)
		}
	}
	resp := read(t, logs, &pb.LogReadRequest{Owner: app1})
	got := resp.GetLines()
	if len(got) == 0 || !got[len(got)-1].GetTime().AsTime().Equal(logLine(101*perCall-1, "").GetTime().AsTime()) {
		t.Errorf("the newest line kept isn't the last appended")
	}
}

// A later container of the same name has none of an earlier one's lines.
func TestLogOwnersApart(t *testing.T) {
	_, logs := startLogs(t)
	node := uuid.New()
	appendLines(t, logs, app1, node, logLine(1, "the old one's"))
	later := &pb.LogOwner{Container: "app1", Created: timestamppb.New(logStart)}
	if resp := read(t, logs, &pb.LogReadRequest{Owner: later}); len(resp.GetLines()) != 0 || resp.GetMore() {
		t.Errorf("Read of a later container = %q, more %t, want nothing", texts(resp.GetLines()), resp.GetMore())
	}
}

// Delete deletes every line of one owner, of every node, and no other's.
func TestLogDelete(t *testing.T) {
	a, logs := startLogs(t)
	nodeA, nodeB := uuid.New(), uuid.New()
	later := &pb.LogOwner{Container: "app1", Created: timestamppb.New(logStart)}
	appendLines(t, logs, app1, nodeA, logLine(1, "a"))
	appendLines(t, logs, app1, nodeB, logLine(2, "b"))
	appendLines(t, logs, later, nodeA, logLine(3, "kept"))
	for _, owner := range []*pb.LogOwner{app1, app1} { // one with nothing is no error
		if _, err := logs.Delete(t.Context(), &pb.LogDeleteRequest{Owner: owner}); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
	if resp := read(t, logs, &pb.LogReadRequest{Owner: app1}); len(resp.GetLines()) != 0 {
		t.Errorf("Read of the deleted = %q, want nothing", texts(resp.GetLines()))
	}
	if _, err := os.Stat(a.logDir(app1)); !os.IsNotExist(err) {
		t.Errorf("the deleted owner's folder: %v, want it gone", err)
	}
	if got := texts(read(t, logs, &pb.LogReadRequest{Owner: later}).GetLines()); !slices.Equal(got, []string{"kept"}) {
		t.Errorf("Read of the other = %q, want its line", got)
	}
	list, err := logs.List(t.Context(), &pb.LogListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.GetOwners()) != 1 || !proto.Equal(list.GetOwners()[0], later) {
		t.Errorf("List = %v, want %v alone", list.GetOwners(), later)
	}
	if _, err := logs.Delete(t.Context(), &pb.LogDeleteRequest{Owner: later}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(a.logDir(later))); !os.IsNotExist(err) {
		t.Errorf("the container's folder: %v, want it gone with its last owner", err)
	}
}

// A record half written at a file's end, as a crash leaves one, is not read,
// and is cut off before lines are appended after it.
func TestLogTornRecord(t *testing.T) {
	cut, err := encodeLine(logLine(2, "a line cut in its text"))
	if err != nil {
		t.Fatal(err)
	}
	zeros := make([]byte, 4096)
	for name, torn := range map[string][]byte{
		"a length, then zeros":            append([]byte{0x20}, zeros...),
		"a record cut in its text, zeros": append(slices.Clone(cut.data[:len(cut.data)-12]), zeros...),
		"a length alone":                  {0x80},
		"a record cut":                    {0x20, 0x08, 0x01},
		"a tail of zeros":                 {0, 0, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			a, logs := startLogs(t)
			node := uuid.New()
			appendLines(t, logs, app1, node, logLine(1, "whole"))
			files, _ := a.logFiles(t, app1)
			f, err := os.OpenFile(files[0], os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(torn); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if got := texts(read(t, logs, &pb.LogReadRequest{Owner: app1}).GetLines()); !slices.Equal(got, []string{"whole"}) {
				t.Errorf("Read = %q, want the whole line", got)
			}
			appendLines(t, logs, app1, node, logLine(2, "after"))
			if got := texts(read(t, logs, &pb.LogReadRequest{Owner: app1}).GetLines()); !slices.Equal(got, []string{"whole", "after"}) {
				t.Errorf("Read after an append = %q, want both lines", got)
			}
		})
	}
}

// A record that runs into the zeros a file ends in is torn, wherever it was
// cut; a whole one ending in a zero byte is not.
func TestLogDecodeTornAtEveryByte(t *testing.T) {
	encode := func(text string) []byte {
		r, err := encodeLine(logLine(1, text))
		if err != nil {
			t.Fatal(err)
		}
		return r.data
	}
	first, second := encode("first"), encode("the second line")
	endsInZero := second
	for i := 0; endsInZero[len(endsInZero)-1] != 0; i++ {
		if i == 100_000 {
			t.Fatal("no record found that ends in a zero byte")
		}
		endsInZero = encode("line " + strconv.Itoa(i))
	}
	zeros := make([]byte, 4096)
	decodes := func(what string, data []byte, lines int, whole int) {
		t.Helper()
		got, n, err := decodeLines(data)
		if err != nil || len(got) != lines || n != int64(whole) {
			t.Errorf("%s: %d lines of %d bytes, %v, want %d of %d", what, len(got), n, err, lines, whole)
		}
	}
	for _, record := range [][]byte{second, endsInZero} {
		both := slices.Concat(first, record)
		decodes("a whole record", both, 2, len(both))
		decodes("a whole record, then zeros", slices.Concat(both, zeros), 2, len(both))
		for cut := range len(record) {
			part := slices.Concat(first, record[:cut])
			decodes(fmt.Sprintf("cut at %d", cut), part, 1, len(first))
			torn := slices.Concat(part, zeros)
			if bytes.HasPrefix(torn, both) {
				continue // the bytes cut were zeros: the record is whole
			}
			decodes(fmt.Sprintf("cut at %d, then zeros", cut), torn, 1, len(first))
		}
	}
	// Damage anywhere but the tail is an error.
	for i := range first {
		damaged := slices.Concat(first, second)
		damaged[i] ^= 0x01
		if lines, _, err := decodeLines(damaged); err == nil && i > 0 {
			t.Errorf("byte %d damaged: %d lines, want an error", i, len(lines))
		}
	}
}

// Container names and node IDs are elements of the files' paths: others are
// refused, as are owners and lines with no time.
func TestLogBadRequests(t *testing.T) {
	_, logs := startLogs(t)
	node := uuid.New().String()
	line := []*pb.LogLine{logLine(1, "x")}
	bad := []*pb.LogOwner{
		nil,
		{Container: "app1"},
		{Container: "", Created: app1.GetCreated()},
		{Container: "../kv", Created: app1.GetCreated()},
		{Container: "a/b", Created: app1.GetCreated()},
		{Container: "app1", Created: timestamppb.New(time.Unix(0, 0))},
		{Container: "app1", Created: timestamppb.New(time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC))},
	}
	invalid := func(what string, err error) {
		t.Helper()
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s = %v, want InvalidArgument", what, err)
		}
	}
	for _, owner := range bad {
		_, err := logs.Append(t.Context(), &pb.LogAppendRequest{Owner: owner, NodeId: node, Lines: line})
		invalid(fmt.Sprintf("Append of %v", owner), err)
		_, err = logs.Read(t.Context(), &pb.LogReadRequest{Owner: owner})
		invalid(fmt.Sprintf("Read of %v", owner), err)
		_, err = logs.Delete(t.Context(), &pb.LogDeleteRequest{Owner: owner})
		invalid(fmt.Sprintf("Delete of %v", owner), err)
	}
	for _, id := range []string{"", "..", "node-a", strings.ToUpper(node)} {
		_, err := logs.Append(t.Context(), &pb.LogAppendRequest{Owner: app1, NodeId: id, Lines: line})
		invalid("Append from node "+id, err)
		_, err = logs.Read(t.Context(), &pb.LogReadRequest{Owner: app1, NodeId: &id})
		invalid("Read of node "+id, err)
	}
	_, err := logs.Append(t.Context(), &pb.LogAppendRequest{Owner: app1, NodeId: node, Lines: []*pb.LogLine{logLine(1, "x"), {Text: "no time"}}})
	invalid("Append of a line with no time", err)
	_, err = logs.Read(t.Context(), &pb.LogReadRequest{Owner: app1, Before: &timestamppb.Timestamp{Nanos: -1}})
	invalid("Read before no time", err)
	if resp := read(t, logs, &pb.LogReadRequest{Owner: app1}); len(resp.GetLines()) != 0 {
		t.Errorf("refused appends kept %q", texts(resp.GetLines()))
	}
}

// Services whose copy of the logs' folder isn't in charge answer every call
// Unavailable.
func TestLogNotInCharge(t *testing.T) {
	a := newTestNodes().start(t, uuid.New(), t.TempDir())
	other := uuid.New()
	a.setClusterFolders(t, logFolder(other, 1, a.id, other))
	logs := a.logService()
	errs := map[string]error{}
	_, errs["Append"] = logs.Append(t.Context(), &pb.LogAppendRequest{Owner: app1, NodeId: a.id.String(), Lines: []*pb.LogLine{logLine(1, "x")}})
	_, errs["Read"] = logs.Read(t.Context(), &pb.LogReadRequest{Owner: app1})
	_, errs["List"] = logs.List(t.Context(), &pb.LogListRequest{})
	_, errs["Delete"] = logs.Delete(t.Context(), &pb.LogDeleteRequest{Owner: app1})
	for call, err := range errs {
		if connect.CodeOf(err) != connect.CodeUnavailable {
			t.Errorf("%s = %v, want Unavailable", call, err)
		}
	}
}
