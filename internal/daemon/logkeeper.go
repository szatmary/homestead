package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
)

const (
	// keepInterval is how often a container's new lines are sent.
	keepInterval = 5 * time.Second
	// keepTimeout bounds a send: longer than the leader's own call
	// (logsTimeout).
	keepTimeout = logsTimeout + 5*time.Second
	// keepLines and keepBytes are the most lines and marks, and about the
	// most bytes of them, that are held unsent: the rest wait in the
	// container's log.
	keepLines = 1000
	keepBytes = 1 << 20
)

// logsToKeep is what the log keeper works from: the containers of the node's
// list, as setWorkloads last had it.
type logsToKeep struct {
	mu     sync.Mutex
	listed bool                  // whether there is a list yet
	kept   map[string]*time.Time // each container's creation, or nil with Keep logs off
	due    chan struct{}         // the list may have changed; holds one
}

func (l *logsToKeep) set(specs []workload.Spec, ws []records.Workload) {
	kept := make(map[string]*time.Time, len(specs))
	for _, s := range specs {
		kept[s.Name] = nil
	}
	for _, w := range ws {
		if _, mine := kept[w.Name]; mine && w.Placement.KeepLogs {
			kept[w.Name] = &w.Created
		}
	}
	l.mu.Lock()
	l.kept, l.listed = kept, true
	l.mu.Unlock()
	select {
	case l.due <- struct{}{}:
	default:
	}
}

func (l *logsToKeep) get() (kept map[string]*time.Time, listed bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.kept, l.listed // a map set replaces, and never changes
}

// runLogKeeper sends the lines of each container of the node's list that has
// Keep logs on to the kept logs, until ctx ends: a logKeeper for each, and
// nothing for any other. It deletes the positions of the containers that
// have left the list.
func (c *Core) runLogKeeper(ctx context.Context) error {
	failures := failurelog.New[string](c.cfg.Log, slog.LevelWarn, "container")
	type keeping struct {
		created time.Time
		run     *workRun
	}
	running := map[string]keeping{}
	defer func() {
		for _, k := range running {
			k.run.stop()
		}
	}()
	for {
		if kept, listed := c.logsToKeep.get(); listed {
			for name, k := range running {
				if created := kept[name]; created == nil || !created.Equal(k.created) {
					k.run.stop()
					delete(running, name)
					failures.Recovered(name, "a container's logs are no longer kept from this node")
				}
			}
			if err := c.forgetPositions(kept); err != nil {
				failures.Failed("", "deleting where the logs of containers that are gone were left failed", err)
			}
			for name, created := range kept {
				if _, ok := running[name]; ok || created == nil {
					continue
				}
				k := &logKeeper{c: c, name: name, created: *created, failures: failures}
				running[name] = keeping{created: *created, run: startWorkRun(ctx, "keeping the logs of "+name, k.run)}
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-c.logsToKeep.due:
		}
	}
}

// logKeeper sends one container's new lines to the kept logs. What it was
// sent and is kept, it doesn't send again: it saves how far that is, and the
// next daemon goes on from there. What it holds is lost with the daemon, but
// not its place in the container's log.
type logKeeper struct {
	c        *Core
	name     string
	created  time.Time
	failures *failurelog.Log[string]

	from   workload.LogPosition // where to start following
	follow *workload.Follower   // nil until the container's logs can be read
	lines  []*pb.LogLine        // read and not known to be kept, blanked
	bytes  int                  // of lines
	// again is whether the first of lines may be kept already: an answer was
	// lost, maybe the last daemon's.
	again bool
}

func (k *logKeeper) run(ctx context.Context) error {
	defer k.close()
	var err error
	if k.from, err = k.c.loadPosition(k.name, k.created); err != nil {
		k.failures.Failed(k.name, "reading where a container's logs were left failed: they are kept from their start", err)
	}
	k.again = true
	tick := k.c.cfg.Clock.NewTicker(logPoll)
	defer tick.Stop()
	sent := k.c.cfg.Clock.Now() // when lines were last sent
	for {
		err, sends := k.poll(ctx), false
		// A full keeper doesn't wait, unless its last send failed.
		if now := k.c.cfg.Clock.Now(); len(k.lines) > 0 && (now.Sub(sent) >= keepInterval || k.full() && !k.again) {
			sent, sends = now, true
			err = errors.Join(err, k.send(ctx))
		}
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			k.failures.Failed(k.name, "keeping a container's logs failed", err)
		case sends:
			k.failures.Recovered(k.name, "a container's logs are kept again")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C():
		}
	}
}

func (k *logKeeper) close() {
	if k.follow == nil {
		return
	}
	if err := k.follow.Close(); err != nil {
		k.c.cfg.Log.Warn("closing a container's logs failed", "container", k.name, "err", err)
	}
	k.follow = nil
}

// room is what lines there is room for; full says that there is none.
func (k *logKeeper) room() (room workload.LogLimit, full bool) {
	return workload.LogLimit{Lines: keepLines - workload.MaxPollMarks, Bytes: keepBytes}.Less(len(k.lines), k.bytes)
}

func (k *logKeeper) full() bool {
	_, full := k.room()
	return full
}

// poll looks once for new lines. If there is no room for them, it only keeps
// up with the container's log.
func (k *logKeeper) poll(ctx context.Context) error {
	room, full := k.room()
	if full {
		return k.follow.KeepUp() // which gave the lines held
	}
	if k.follow == nil {
		// As the daemon starts, and as the container is new, what its logs
		// hold isn't known yet: that isn't worth a mark.
		if _, _, ok := k.c.reconciler.LogSecrets(k.name); !ok {
			return nil
		}
		f, err := k.c.reconciler.FollowFrom(k.name, k.from)
		if errors.Is(err, workload.ErrNotHere) {
			return nil // the list has changed: this keeper is stopped next
		}
		if err != nil {
			return err
		}
		k.follow = f
	}
	k.follow.Limit = room
	entries, err := k.follow.Poll(ctx)
	if errors.Is(err, workload.ErrNotHere) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, line := range timedLines(entries, k.c.cfg.Clock.Now()) {
		k.lines = append(k.lines, line)
		k.bytes += proto.Size(line)
	}
	return nil
}

// send sends the lines held, and once they are kept, saves how far that is.
func (k *logKeeper) send(ctx context.Context) error {
	req := &pb.KeepLogRequest{Owner: logOwner(k.name, k.created), Lines: k.lines, Again: k.again}
	k.again = true
	if err := k.c.sendLog(ctx, req); err != nil {
		return err
	}
	k.lines, k.bytes, k.again = nil, 0, false
	return k.c.savePosition(k.name, k.created, k.follow.Position())
}

// sendLog has the leader keep the lines of req (keepLog), as this node's.
func (c *Core) sendLog(ctx context.Context, req *pb.KeepLogRequest) error {
	ctx, cancel := context.WithTimeout(ctx, keepTimeout)
	defer cancel()
	leader, addr, ok := c.LeaderAddr()
	switch {
	case !ok:
		return ErrNoLeader
	case leader == c.id.ID:
		return c.keepLog(ctx, leader, req)
	case addr == "":
		return fmt.Errorf("daemon: no address is known for node %s, which leads", leader)
	}
	_, err := c.peerClient(addr).KeepLog(transport.WithPeer(ctx, leader), req)
	return err
}

// timedLines is entries, read at now, as they are kept, each with a time, as
// the kept logs need, which order them by it. An app's line has its own,
// unless it is one no kept line may have. A mark or a line of Podman's has
// now, or the time of the app's next line, if that is earlier: a log read
// long after it was written keeps its order.
func timedLines(entries []workload.LogEntry, now time.Time) []*pb.LogLine {
	lines := make([]*pb.LogLine, len(entries))
	next := now
	for i, e := range slices.Backward(entries) {
		line := logLine(e)
		if at := e.Time; line.Time == nil {
			line.Time = timestamppb.New(next)
		} else if !at.After(time.Unix(0, 0)) || at.After(time.Unix(0, math.MaxInt64)) {
			line.Time = timestamppb.New(now)
		} else if at.Before(now) {
			next = at
		}
		lines[i] = line
	}
	return lines
}

// A keptPosition is the file logs/<container>.kept: how far the container's
// logs are known to be kept. It is replaced whole, so that a daemon that
// stops leaves the last; it isn't synced, as a machine that stops starts its
// containers again, with new logs.
type keptPosition struct {
	Created  time.Time // the container's creation
	Position workload.LogPosition
}

const keptSuffix = ".kept"

func (c *Core) logsDir() string { return filepath.Join(c.cfg.DataDir, "logs") }

// loadPosition returns the position saved of the container name, created at
// created: the zero value if there is none.
func (c *Core) loadPosition(name string, created time.Time) (workload.LogPosition, error) {
	path := filepath.Join(c.logsDir(), name+keptSuffix)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var p keptPosition
	if err := json.Unmarshal(b, &p); err != nil {
		return "", fmt.Errorf("daemon: %s: %w", path, err)
	}
	if !p.Created.Equal(created) {
		return "", nil // an earlier container's of the name
	}
	return p.Position, nil
}

func (c *Core) savePosition(name string, created time.Time, position workload.LogPosition) error {
	b, err := json.Marshal(keptPosition{Created: created, Position: position})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.logsDir(), 0o700); err != nil {
		return err
	}
	path := filepath.Join(c.logsDir(), name+keptSuffix)
	if err := os.WriteFile(path+".new", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// forgetPositions deletes the position saved of each container that isn't in
// kept, the node's list.
func (c *Core) forgetPositions(kept map[string]*time.Time) error {
	entries, err := os.ReadDir(c.logsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		name, ok := strings.CutSuffix(strings.TrimSuffix(e.Name(), ".new"), keptSuffix)
		if _, listed := kept[name]; !ok || listed {
			continue
		}
		if err := os.Remove(filepath.Join(c.logsDir(), e.Name())); err != nil {
			return err
		}
	}
	return nil
}
