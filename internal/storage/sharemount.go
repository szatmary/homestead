package storage

import (
	"errors"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// shareMount is the FUSE mount of one share on this node: the whole share,
// at its mount point (nodefiles.ShareMountPoint), which each container that
// uses the share binds. A share on this node is its folder; one on another
// node is one session of it there (remoteShare), so locks hold among this
// node's containers. A Cluster folder is a session of its copy in charge, at
// its node, this node too. The share is mounted as the
// first container wants it, and unmounted once none does. A session whose
// server restarts is resumed under the mount; one that breaks is unmounted
// at once: the containers that use the share wait, are
// stopped, and let go of it, and it is mounted afresh then. A read-only
// share is mounted read only: the kernel refuses every change at once,
// before the share's folder does.
type shareMount struct {
	c     *client
	id    string
	point string
	wake  chan struct{} // run has work

	mu      sync.Mutex
	share   *pb.StorageShare // the next mount is of it
	leaving bool
	st      shareState

	mounted *mountedShare // only run uses it
}

// shareState is how the mount of a share stands, for the containers that
// use it.
type shareState struct {
	// files is the share while it is mounted and its session works; nil
	// otherwise.
	files fileServer
	// gen counts the mounts made, and the leave: a container on an earlier
	// mount is mounted anew, and what step found before a change isn't
	// stored.
	gen uint64
	// failure is why the share isn't mounted, while files is nil; nil while
	// it is still to be mounted.
	failure *failure
}

// mountedShare is a share mounted.
type mountedShare struct {
	files      fileServer // closed once the server ends
	unmounting bool
	ended      chan struct{} // closed once the server has ended
}

func (c *client) newShareMount(sh *pb.StorageShare) *shareMount {
	return &shareMount{
		c: c, id: sh.GetId(), point: nodefiles.ShareMountPoint(c.run, sh.GetId()),
		wake:  make(chan struct{}, 1),
		share: sh,
	}
}

// status returns how the share's mount stands.
func (s *shareMount) status() shareState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st
}

// poke tells run it has work.
func (s *shareMount) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// want reports whether the mount serves sh, its share as it is now: it
// isn't leaving, and sh is on the same node, in the same folder if that is
// this one, read only or not as before, and, for a Cluster folder, of the
// same generation: a new copy in charge, or a new generation of the same,
// mounts it afresh. If it does, its next mount is of sh, with its name and
// address: a folder that changes on another node ends the session there,
// which breaks it.
func (s *shareMount) want(sh *pb.StorageShare) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.share
	if s.leaving || sh.GetNodeId() != old.GetNodeId() || sh.GetFolder() != old.GetFolder() || sh.GetReadOnly() != old.GetReadOnly() ||
		sh.GetGeneration() != old.GetGeneration() {
		return false
	}
	s.share = sh
	return true
}

// leave unmounts the share: its run ends once the mount has let go. It
// counts as a change (gen), so a mount step makes meanwhile isn't stored.
func (s *shareMount) leave() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.leaving = true
	s.st = shareState{gen: s.st.gen + 1}
	s.poke()
}

// set sets how the share's mount stands, and tells the containers' mounts,
// unless it has changed since gen, when step read it: then leave has poked
// run to step again.
func (s *shareMount) set(gen uint64, st shareState) {
	s.mu.Lock()
	if s.st.gen != gen {
		s.mu.Unlock()
		return
	}
	s.st = st
	s.mu.Unlock()
	s.c.pokeMounts()
}

// failed records f, why the share isn't mounted, keeping gen, the count of
// its mounts when step read it, as set does. f's error is logged whenever
// the detail or the problem changes.
func (s *shareMount) failed(gen uint64, f *failure) {
	s.mu.Lock()
	old := s.st.failure
	s.mu.Unlock()
	if old == nil || old.detail != f.detail || !proto.Equal(old.share, f.share) {
		s.c.log.Warn("storage: a share isn't mounted: "+f.detail, "share", s.id, "err", f.err)
	}
	s.set(gen, shareState{gen: gen, failure: f})
}

// run mounts and unmounts the share as it is wanted, until it is left out
// and let go: its server has ended.
func (s *shareMount) run() {
	for {
		done, again := s.step()
		if done {
			return
		}
		var retry <-chan time.Time
		if again {
			retry = time.After(retryPause)
		}
		select {
		case <-s.wake:
		case <-retry:
		}
	}
}

// step does what the share's state asks now. It reports whether the mount
// has been let go, and whether to step again after retryPause.
func (s *shareMount) step() (done, again bool) {
	s.mu.Lock()
	share, leaving, gen := s.share, s.leaving, s.st.gen
	s.mu.Unlock()
	if p := s.mounted; p != nil {
		select {
		case <-p.ended:
			s.mounted = nil
			if err := p.files.close(); err != nil {
				s.c.log.Warn("storage: a share's mount ended, and its backend didn't close", "share", s.id, "err", err)
			}
			if !p.unmounting {
				// Unmounted from outside: its containers wait for a new mount.
				s.set(gen, shareState{gen: gen})
			}
		default:
			if p.unmounting {
				return false, false
			}
			broken := p.files.problem()
			if !leaving && broken == nil {
				return false, false
			}
			if err := detach(s.point, s.c.log); err != nil {
				s.c.log.Warn("storage: a share's mount not wanted is still mounted", "share", s.id, "err", err)
				return false, true
			}
			p.unmounting = true
			if r, ok := p.files.(*remoteShare); ok {
				r.leave()
			}
			if broken != nil {
				s.failed(gen, shareFailure(share, broken))
			}
			return false, false
		}
	}
	if leaving {
		return true, false
	}
	files, err := s.open(share)
	if err != nil {
		s.failed(gen, shareFailure(share, err))
		return false, true
	}
	server, err := mountAt(s.point, files, mountOptions{shared: sharedEntryTimeout, readOnly: share.GetReadOnly()}, s.c.log)
	if err != nil {
		s.failed(gen, &failure{detail: "can't set up " + share.GetName(), err: errors.Join(err, files.close())})
		return false, true
	}
	p := &mountedShare{files: files, ended: make(chan struct{})}
	s.mounted = p
	go func() {
		server.Wait()
		close(p.ended)
		s.poke()
	}()
	s.set(gen, shareState{files: files, gen: gen + 1})
	return false, false
}

// open opens sh: its folder, on this node, read only if sh is, or a session
// of it at its node, which pokes run as it breaks. A failure is a few words
// for the page, wrapping its cause.
func (s *shareMount) open(sh *pb.StorageShare) (fileServer, error) {
	dir := sh.GetFolder()
	if dir == "" {
		return openRemoteShare(s.c.calls, s.c.h3, sh, s.c.log, s.poke)
	}
	f, err := openShareFolder(dir, nodefiles.OwnDirs(s.c.dir), s.c.handles, sh.GetReadOnly(), s.c.log)
	if err != nil {
		return nil, folderProblem(sh.GetNodeName(), err, "can't open the folder")
	}
	return f, nil
}
