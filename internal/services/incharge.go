package services

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/storage"
)

// The runner of each copy in charge this node keeps (clusterfolders.go): it opens
// the copy, keeps its mirrors, opens it anew once it broke, and closes it
// once it is stopped.

// retryPause is the pause before a copy in charge that didn't open, or
// broke, is opened again.
const retryPause = time.Second

// inCharge runs this node's copy in charge of one Cluster folder, at one
// generation of one creation of its container: it claims the folder of the
// container's copies (synced.claim) and opens it, waiting while an earlier
// creation's copies, removed with their data, are there, the copy is still
// in use on this node, or its takeover waits for the previous copy in
// charge; keeps its mirrors as SetClusterFolders lists the folder's copies; opens
// it anew once it broke, as a call couldn't be logged; and closes it once
// it is stopped.
type inCharge struct {
	s          *clusterFolders
	key        folderKey
	generation uint64
	created    time.Time // the container's
	// copyLog is the log the copy is opened with, which names the
	// generation: the copy names its container and folder itself. log
	// names all three, for the runner's own lines.
	copyLog  *slog.Logger
	log      *slog.Logger
	waits    *failurelog.Log[struct{}] // of the opens that wait
	failures *failurelog.Log[struct{}] // of the opens that fail
	// ctx is the context of the copy's calls to other nodes, which ends as
	// the runner does, or as it is stopped while no copy is open: a
	// takeover then ends at once.
	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{} // a step is due

	// Under s.mu:
	want     clusterFolder
	copy     *storage.CopyInCharge // open; nil while it isn't
	release  func()                // lets go of the claim copy holds (synced.claim), once it has closed
	stopping bool
}

// startInCharge starts the runner of this node's copy in charge of f.
// s.mu is held.
func (s *clusterFolders) startInCharge(f clusterFolder) *inCharge {
	ctx, cancel := context.WithCancel(context.Background())
	copyLog := s.log.With("generation", f.generation)
	log := copyLog.With("container", f.key.container, "folder", f.key.path)
	r := &inCharge{
		s: s, key: f.key, generation: f.generation, created: f.created, copyLog: copyLog, log: log,
		waits:    failurelog.New[struct{}](log, slog.LevelInfo, ""),
		failures: failurelog.New[struct{}](log, slog.LevelWarn, ""),
		ctx:      ctx, cancel: cancel, wake: make(chan struct{}, 1),
		want: f,
	}
	s.runners.Go(r.run)
	return r
}

// set takes f, the folder as SetClusterFolders names it now, at the runner's
// generation and creation. s.mu is held.
func (r *inCharge) set(f clusterFolder) {
	r.want = f
	r.poke()
}

// stop has the runner let go of its copy, and end. s.mu is held.
func (r *inCharge) stop() {
	r.stopping = true
	if r.copy == nil {
		r.cancel()
	}
	r.poke()
}

// poke has the runner step.
func (r *inCharge) poke() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *inCharge) run() {
	defer r.cancel()
	for {
		r.s.mu.Lock()
		want, open, stopping := r.want, r.copy, r.stopping
		r.s.mu.Unlock()
		if stopping {
			r.letGo()
			return
		}
		again := false
		switch {
		case open == nil:
			again = !r.open(want)
		case open.Problem() != nil:
			r.log.Warn("services: a Cluster folder's copy in charge can't log its calls: it opens anew, and its log begins anew", "err", open.Problem())
			r.letGo()
			again = true
		default:
			open.SetMirrors(r.s.mirrorsOf(want))
		}
		var retry <-chan time.Time
		if again {
			retry = r.s.clock.After(retryPause)
		}
		select {
		case <-r.wake:
		case <-retry:
		}
	}
}

// open claims the folder of the container's copies, opens the copy in
// charge of want, and reports whether it did, or the runner stops. An open
// that waits is logged at Info, and one that fails at Warn, each once until
// its error changes.
func (r *inCharge) open(want clusterFolder) bool {
	var opened *storage.CopyInCharge
	release, err := r.s.claim(r.key.container, r.created)
	if err == nil {
		opened, err = storage.OpenCopyInCharge(r.s.dir, r.key.container, r.key.path, r.s.storageClusterFolder(want), r.s.nodes, r.ctx, r.s.clock, r.copyLog, r.poke)
		if err != nil {
			release()
		}
	}
	switch {
	case err != nil && r.ctx.Err() != nil:
		return true
	case err != nil && (errors.Is(err, errOldCopiesErased) || storage.Waiting(err)):
		r.waits.Failed(struct{}{}, "services: a Cluster folder's copy in charge waits to open", err)
		return false
	case err != nil:
		r.failures.Failed(struct{}{}, "services: a Cluster folder's copy in charge can't open: it is tried again", err)
		return false
	}
	r.waits.Recovered(struct{}{}, "services: a Cluster folder's copy in charge opened")
	r.failures.Recovered(struct{}{}, "services: a Cluster folder's copy in charge opened")
	r.s.mu.Lock()
	r.copy, r.release = opened, release
	r.s.mu.Unlock()
	r.s.publishShares()
	return true
}

// letGo ends the sessions of the copy in charge, if one is open, closes
// it, and lets go of its claim.
func (r *inCharge) letGo() {
	r.s.mu.Lock()
	open, release := r.copy, r.release
	r.copy, r.release = nil, nil
	r.s.mu.Unlock()
	if open == nil {
		return
	}
	r.s.publishShares()
	if err := open.Close(); err != nil {
		r.log.Warn("services: a Cluster folder's copy in charge didn't close cleanly", "err", err)
	}
	release()
}
