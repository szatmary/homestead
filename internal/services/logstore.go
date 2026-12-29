package services

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"math"
	"path"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
)

// The kept logs (LogService), which the services serve on their port, to
// calls that carry the token, from their copy in charge of the logs' Cluster
// folder (clusterfiles.go). The folder holds
//
//	<container>/<creation>/<node>/<first>
//
// an owner's lines from one node, in files of records, in the order they were
// appended: a LogLine's length as a varint, the LogLine, and the CRC-32C of
// the LogLine, 4 bytes little-endian. <creation> and <first> are nanoseconds
// since 1970: the container's creation, and the time of the file's first
// line, or one past the name before it, should that line be no later, as
// after the node's clock stepped back, so that a node's files are in the
// order of their names.

// The limits of the kept logs.
const (
	logFileBytes  = 4 << 20   // a new file once one holds this much
	logOwnerBytes = 100 << 20 // an owner's lines; the oldest files go first
	logReadLines  = 500       // a Read's lines, but for those of its oldest time
	logReadBytes  = 1 << 20   // a Read's bytes of lines, likewise
)

// logChecksum is the table of a record's checksum, and checksumBytes its
// length.
var logChecksum = crc32.MakeTable(crc32.Castagnoli)

const checksumBytes = 4

// logsKey is the logs' Cluster folder.
var logsKey = folderKey{container: records.LogsName, path: records.LogsFolder}

// logService is LogService, served from this node's copy in charge of the
// logs' folder, which clusterFolders keeps. Its calls run one at a time.
type logService struct {
	clusterFolders *clusterFolders

	mu sync.Mutex
	// spans is what each file read or written holds, by its path, so that a
	// file is read only if its lines are wanted.
	spans map[string]logSpan
}

var _ pbconnect.LogServiceHandler = (*logService)(nil)

func newLogService(s *clusterFolders) *logService {
	return &logService{clusterFolders: s, spans: map[string]logSpan{}}
}

// logSpan is what a file of lines holds, as it was at size and modified.
type logSpan struct {
	size           int64
	modified       time.Time
	whole          int64 // the bytes of its whole records
	oldest, newest int64 // the times of its lines, 0 with none
}

// cover counts a line written at into s.
func (s *logSpan) cover(at int64) {
	if s.oldest == 0 || at < s.oldest {
		s.oldest = at // a line's time is after 1970 (unixNano)
	}
	s.newest = max(s.newest, at)
}

// logFile is a file of an owner's lines.
type logFile struct {
	node     string
	first    int64 // its name
	path     string
	size     int64
	modified time.Time
}

// keptLine is a line read from the file first of node, its index there.
type keptLine struct {
	line  *pb.LogLine
	at    int64
	first int64
	index int
}

// compareKept orders lines by their times, and those of one time by node,
// and then as they were appended.
func compareKept(a, b keptLine) int {
	return cmp.Or(cmp.Compare(a.at, b.at), cmp.Compare(a.line.GetNodeId(), b.line.GetNodeId()),
		cmp.Compare(a.first, b.first), cmp.Compare(a.index, b.index))
}

func (l *logService) Append(ctx context.Context, req *pb.LogAppendRequest) (*pb.LogAppendResponse, error) {
	dir, err := ownerDir(req.GetOwner())
	if err != nil {
		return nil, err
	}
	if _, err := canonical("node_id", req.GetNodeId()); err != nil {
		return nil, invalidArgument(err)
	}
	records := make([]logRecord, len(req.GetLines()))
	for i, line := range req.GetLines() {
		if records[i], err = encodeLine(line); err != nil {
			return nil, invalidArgument(fmt.Errorf("line %d: %w", i, err))
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err // the caller gave up, and may have sent the lines again already
	}
	f, err := folderInCharge(l.clusterFolders, logsKey, "kept logs")
	if err != nil {
		return nil, err
	}
	nodeDir := path.Join(dir, req.GetNodeId())
	if req.GetAgain() {
		if records, err = l.notKept(f, nodeDir, records); err != nil {
			return nil, fileFailed(err)
		}
	}
	if err := l.append(f, nodeDir, records); err != nil {
		return nil, fileFailed(err)
	}
	if err := l.trim(f, dir); err != nil {
		return nil, fileFailed(err)
	}
	return &pb.LogAppendResponse{}, nil
}

func (l *logService) Read(_ context.Context, req *pb.LogReadRequest) (*pb.LogReadResponse, error) {
	dir, err := ownerDir(req.GetOwner())
	if err != nil {
		return nil, err
	}
	before := int64(math.MaxInt64)
	if req.Before != nil {
		if before, err = unixNano(req.GetBefore()); err != nil {
			return nil, invalidArgument(fmt.Errorf("before: %w", err))
		}
	}
	if req.NodeId != nil {
		if _, err := canonical("node_id", req.GetNodeId()); err != nil {
			return nil, invalidArgument(err)
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := folderInCharge(l.clusterFolders, logsKey, "kept logs")
	if err != nil {
		return nil, err
	}
	files, err := ownerFiles(f, dir)
	if err != nil {
		return nil, fileFailed(err)
	}
	if req.NodeId != nil {
		files = slices.DeleteFunc(files, func(file logFile) bool { return file.node != req.GetNodeId() })
	}
	resp, err := l.read(f, files, before)
	if err != nil {
		return nil, fileFailed(err)
	}
	return resp, nil
}

func (l *logService) List(context.Context, *pb.LogListRequest) (*pb.LogListResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := folderInCharge(l.clusterFolders, logsKey, "kept logs")
	if err != nil {
		return nil, err
	}
	containers, err := f.ReadDir(".")
	if err != nil {
		return nil, fileFailed(err)
	}
	resp := &pb.LogListResponse{}
	for _, c := range containers {
		creations, err := f.ReadDir(c.Name())
		if err != nil {
			return nil, fileFailed(err)
		}
		for _, e := range creations {
			created, err := strconv.ParseInt(e.Name(), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("services: the logs' folder holds %q, which is no creation of a container", path.Join(c.Name(), e.Name()))
			}
			resp.Owners = append(resp.Owners, &pb.LogOwner{Container: c.Name(), Created: timestamppb.New(time.Unix(0, created))})
		}
	}
	return resp, nil
}

func (l *logService) Delete(_ context.Context, req *pb.LogDeleteRequest) (*pb.LogDeleteResponse, error) {
	dir, err := ownerDir(req.GetOwner())
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := folderInCharge(l.clusterFolders, logsKey, "kept logs")
	if err != nil {
		return nil, err
	}
	if err := l.delete(f, dir); err != nil {
		return nil, fileFailed(err)
	}
	return &pb.LogDeleteResponse{}, nil
}

// ownerDir is the folder of owner's lines, or InvalidArgument unless it
// names a container and its creation.
func ownerDir(owner *pb.LogOwner) (string, error) {
	if err := quadlet.CheckName(owner.GetContainer()); err != nil {
		return "", invalidArgument(fmt.Errorf("the owner's container: %w", err))
	}
	created, err := unixNano(owner.GetCreated())
	if err != nil {
		return "", invalidArgument(fmt.Errorf("the owner's creation: %w", err))
	}
	return path.Join(owner.GetContainer(), strconv.FormatInt(created, 10)), nil
}

// unixNano returns t as nanoseconds since 1970, which it must be after, and
// near enough to for an int64 to hold.
func unixNano(t *timestamppb.Timestamp) (int64, error) {
	if err := t.CheckValid(); err != nil {
		return 0, err
	}
	at := t.AsTime()
	n := at.UnixNano()
	if n <= 0 || !time.Unix(0, n).Equal(at) {
		return 0, fmt.Errorf("%s is no time a log has", at.Format(time.RFC3339))
	}
	return n, nil
}

func invalidArgument(err error) error {
	return connect.NewError(connect.CodeInvalidArgument, "services: "+err.Error()).WithCause(err)
}

// logRecord is a line, without its node, and as a file holds it.
type logRecord struct {
	line *pb.LogLine
	data []byte
	at   int64
}

// encodeLine returns line, which must carry a time, as a file holds it:
// without its node, which the file's path names.
func encodeLine(line *pb.LogLine) (logRecord, error) {
	at, err := unixNano(line.GetTime())
	if err != nil {
		return logRecord{}, fmt.Errorf("its time: %w", err)
	}
	kept := proto.CloneOf(line)
	kept.NodeId = ""
	body, err := proto.Marshal(kept)
	if err != nil {
		return logRecord{}, err
	}
	data := append(protowire.AppendVarint(nil, uint64(len(body))), body...)
	data = binary.LittleEndian.AppendUint32(data, crc32.Checksum(body, logChecksum))
	return logRecord{line: kept, data: data, at: at}, nil
}

// decodeLines returns the lines of data, a file's bytes, and how many of
// them the whole records take. A crash leaves the last write half done: a
// record that data ends within, or one that fails its checksum and runs into
// the zeros data ends in, is torn, and ends the records. A record that fails
// its checksum anywhere else is an error.
func decodeLines(data []byte) (lines []*pb.LogLine, whole int64, err error) {
	written := len(bytes.TrimRight(data, "\x00")) // the bytes before the zeros data ends in
	for rest := data; len(rest) > 0; {
		size, n := protowire.ConsumeVarint(rest)
		if n < 0 {
			if err := protowire.ParseError(n); !errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, 0, err
			}
			break
		}
		if left := len(rest) - n - checksumBytes; left < 0 || size > uint64(left) {
			break
		}
		body := rest[n : n+int(size)]
		end := n + int(size) + checksumBytes
		// No record is empty, as a line has a time: zeros are no record,
		// though they are the checksum of nothing.
		if size == 0 || crc32.Checksum(body, logChecksum) != binary.LittleEndian.Uint32(rest[end-checksumBytes:]) {
			if int(whole)+end > written {
				break
			}
			return nil, 0, fmt.Errorf("the record at byte %d is damaged", whole)
		}
		line := &pb.LogLine{}
		if err := proto.Unmarshal(body, line); err != nil {
			return nil, 0, fmt.Errorf("the record at byte %d: %w", whole, err)
		}
		lines = append(lines, line)
		rest = rest[end:]
		whole += int64(end)
	}
	return lines, whole, nil
}

// notKept returns records without the first of them that are the last lines
// of dir, one node's folder of an owner, already: as many as are.
func (l *logService) notKept(f clusterFiles, dir string, records []logRecord) ([]logRecord, error) {
	files, err := nodeFiles(f, dir)
	if err != nil {
		return nil, err
	}
	var last []*pb.LogLine // the lines of the last files, enough of them
	for i := len(files) - 1; i >= 0 && len(last) < len(records); i-- {
		lines, _, err := l.load(f, files[i], true)
		if err != nil {
			return nil, err
		}
		last = append(lines, last...)
	}
	for n := min(len(last), len(records)); n > 0; n-- {
		if slices.EqualFunc(last[len(last)-n:], records[:n], func(line *pb.LogLine, r logRecord) bool { return proto.Equal(line, r.line) }) {
			return records[n:], nil
		}
	}
	return records, nil
}

// append writes records after the lines of dir, one node's folder of an
// owner, syncing each file written. What a crash left of a record at the end
// of the last file is cut off first.
func (l *logService) append(f clusterFiles, dir string, records []logRecord) error {
	if len(records) == 0 {
		return nil
	}
	files, err := nodeFiles(f, dir)
	if err != nil {
		return err
	}
	var last logFile // the zero value: none yet
	var span logSpan
	if len(files) > 0 {
		last = files[len(files)-1]
		if _, span, err = l.load(f, last, false); err != nil {
			return err
		}
		if span.whole < last.size {
			if err := f.Truncate(last.path, span.whole); err != nil {
				return err
			}
		}
	}
	for len(records) > 0 {
		create := last.path == "" || span.whole >= logFileBytes
		if create {
			last.first = max(records[0].at, last.first+1)
			last.path = path.Join(dir, strconv.FormatInt(last.first, 10))
			span = logSpan{}
		}
		var data []byte
		for len(records) > 0 && span.whole < logFileBytes {
			span.cover(records[0].at)
			span.whole += int64(len(records[0].data))
			data = append(data, records[0].data...)
			records = records[1:]
		}
		delete(l.spans, last.path)
		if err := writeLines(f, last.path, create, data); err != nil {
			return err
		}
		fi, err := f.Stat(last.path)
		if err != nil {
			return err
		}
		span.size, span.modified = fi.Size(), fi.ModTime()
		l.spans[last.path] = span
	}
	return nil
}

// writeLines writes data at the end of the file name, which it makes if
// create, and returns once it is as durable as a Cluster write is.
func writeLines(f clusterFiles, name string, create bool, data []byte) error {
	open := f.Append
	if create {
		open = f.Create
	}
	w, err := open(name)
	if err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		return errors.Join(err, w.Close())
	}
	if err := w.Sync(); err != nil {
		return errors.Join(err, w.Close())
	}
	if err := w.Close(); err != nil {
		return err
	}
	if create {
		return f.syncDir(path.Dir(name))
	}
	return nil
}

// load returns what file holds: its lines, if wanted, and its span, which is
// read from the file only if the lines are wanted or the file isn't as it
// was when last read or written.
func (l *logService) load(f clusterFiles, file logFile, wantLines bool) ([]*pb.LogLine, logSpan, error) {
	span, ok := l.spans[file.path]
	if ok && !wantLines && span.size == file.size && span.modified.Equal(file.modified) {
		return nil, span, nil
	}
	data, err := readValue(f, file.path)
	if err != nil {
		return nil, logSpan{}, err
	}
	lines, whole, err := decodeLines(data)
	if err != nil {
		return nil, logSpan{}, fmt.Errorf("services: the kept lines of %s: %w", file.path, err)
	}
	span = logSpan{size: file.size, modified: file.modified, whole: whole}
	for _, line := range lines {
		span.cover(line.GetTime().AsTime().UnixNano())
	}
	l.spans[file.path] = span
	return lines, span, nil
}

// trim deletes the oldest files of dir, an owner's folder, by name, until
// they hold at most logOwnerBytes.
func (l *logService) trim(f clusterFiles, dir string) error {
	files, err := ownerFiles(f, dir)
	if err != nil {
		return err
	}
	var total int64
	for _, file := range files {
		total += file.size
	}
	for i := 0; total > logOwnerBytes; i++ {
		if err := l.remove(f, files[i].path); err != nil {
			return err
		}
		total -= files[i].size
	}
	return nil
}

// read answers a Read of the lines of files older than before.
func (l *logService) read(f clusterFiles, files []logFile, before int64) (*pb.LogReadResponse, error) {
	type spanned struct {
		logFile
		span logSpan
	}
	var wanted []spanned
	for _, file := range files {
		_, span, err := l.load(f, file, false)
		if err != nil {
			return nil, err
		}
		if span.whole > 0 && span.oldest < before {
			wanted = append(wanted, spanned{file, span})
		}
	}
	slices.SortFunc(wanted, func(a, b spanned) int { return cmp.Compare(b.span.newest, a.span.newest) })

	resp := &pb.LogReadResponse{}
	var found []keptLine // the page so far, in order
	for _, file := range wanted {
		// Once older lines are known to be left out, a file whose lines are
		// all older than the page's changes nothing.
		if resp.More && file.span.newest < found[0].at {
			break
		}
		lines, _, err := l.load(f, file.logFile, true)
		if err != nil {
			return nil, err
		}
		for i, line := range lines {
			if at := line.GetTime().AsTime().UnixNano(); at < before {
				line.NodeId = file.node
				found = append(found, keptLine{line: line, at: at, first: file.first, index: i})
			}
		}
		slices.SortFunc(found, compareKept)
		if n := pageLength(found); n < len(found) {
			found, resp.More = found[len(found)-n:], true
		}
	}
	for _, k := range found {
		resp.Lines = append(resp.Lines, k.line)
	}
	return resp, nil
}

// pageLength is how many of the newest of found, in order, a Read returns:
// at most logReadLines, of at most logReadBytes, and then every other line
// of the oldest time among them.
func pageLength(found []keptLine) int {
	n, size := 0, 0
	for n < len(found) && n < logReadLines {
		size += proto.Size(found[len(found)-1-n].line)
		if n > 0 && size > logReadBytes {
			break
		}
		n++
	}
	for n > 0 && n < len(found) && found[len(found)-1-n].at == found[len(found)-n].at {
		n++
	}
	return n
}

// delete deletes dir, an owner's folder, and its container's once that holds
// no other, if they are there.
func (l *logService) delete(f clusterFiles, dir string) error {
	nodes, err := f.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, node := range nodes {
		nodeDir := path.Join(dir, node.Name())
		files, err := nodeFiles(f, nodeDir)
		if err != nil {
			return err
		}
		for _, file := range files {
			if err := l.remove(f, file.path); err != nil {
				return err
			}
		}
		if err := f.Remove(nodeDir); err != nil {
			return err
		}
	}
	if err := f.Remove(dir); err != nil {
		return err
	}
	if err := f.Remove(path.Dir(dir)); err != nil && !errors.Is(err, syscall.ENOTEMPTY) {
		return err
	}
	return f.syncDir(".")
}

func (l *logService) remove(f clusterFiles, name string) error {
	delete(l.spans, name)
	return f.Remove(name)
}

// ownerFiles returns the files of dir, an owner's folder, of every node, in
// order of name: the oldest first. An owner with no lines has none.
func ownerFiles(f clusterFiles, dir string) ([]logFile, error) {
	nodes, err := f.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var files []logFile
	for _, node := range nodes {
		of, err := nodeFiles(f, path.Join(dir, node.Name()))
		if err != nil {
			return nil, err
		}
		files = append(files, of...)
	}
	slices.SortStableFunc(files, compareNames)
	return files, nil
}

// nodeFiles returns the files of dir, one node's folder of an owner, in
// order of name. A node with no lines has none.
func nodeFiles(f clusterFiles, dir string) ([]logFile, error) {
	entries, err := f.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	files := make([]logFile, len(entries))
	for i, e := range entries {
		name := path.Join(dir, e.Name())
		first, err := strconv.ParseInt(e.Name(), 10, 64)
		if err != nil || !e.Type().IsRegular() {
			return nil, fmt.Errorf("services: the logs' folder holds %q, which is no file of lines", name)
		}
		fi, err := e.Info()
		if err != nil {
			return nil, err
		}
		files[i] = logFile{node: path.Base(dir), first: first, path: name, size: fi.Size(), modified: fi.ModTime()}
	}
	slices.SortFunc(files, compareNames)
	return files, nil
}

func compareNames(a, b logFile) int { return cmp.Compare(a.first, b.first) }
