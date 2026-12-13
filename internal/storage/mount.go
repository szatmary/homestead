package storage

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// mount is the folders of one container on this node: the FUSE mount of
// each Local and Synced folder, and the shares of its Remote folders, which
// their own mounts serve (shareMount). Its run does the mounting and
// unmounting, and keeps its status, which its container starts by, with how
// far each Synced folder's log has come.
type mount struct {
	c         *client
	container string
	wake      chan struct{} // run has work

	mu      sync.Mutex
	folders []wantedFolder // the folders wanted
	gen     uint64         // counts the changes of folders, and of their shares' mounts
	leaving bool
	st      *pb.StorageMountStatus
	synced  map[string]*mirroredFolder // the Synced folders mounted, by path, as run mounts and unmounts them

	mounted map[string]*mountedPath // the Local and Synced folders, by path; only run uses it
	// shareGens holds, by path, the share mount (shareState.gen) each Remote
	// folder was last found on. Only run uses it.
	shareGens map[string]uint64
	// mountedAnew is whether a folder has been mounted since the mount was
	// last READY. Only run uses it.
	mountedAnew bool
}

// mountedPath is the FUSE mount of one Local or Synced folder.
type mountedPath struct {
	folder     wantedFolder // as it was mounted
	point      string
	server     *fuse.Server
	files      fileServer      // the backend it serves: closed once the server ends
	mirrored   *mirroredFolder // files, of a Synced folder; nil for a Local one
	unmounting bool
	broken     *failure      // why it is unmounting, if its folder broke
	ended      chan struct{} // closed once the server has ended
}

// serves reports whether p serves a folder that folders want.
func (p *mountedPath) serves(folders []wantedFolder) bool {
	return slices.ContainsFunc(folders, func(w wantedFolder) bool { return sameMount(p.folder, w) })
}

func (c *client) newMount(w wantedMount) *mount {
	return &mount{
		c: c, container: w.container,
		wake:      make(chan struct{}, 1),
		folders:   w.folders,
		st:        &pb.StorageMountStatus{Container: w.container, State: pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING},
		synced:    map[string]*mirroredFolder{},
		mounted:   map[string]*mountedPath{},
		shareGens: map[string]uint64{},
	}
}

// status returns the mount's status, with the position of each Synced
// folder mounted, in order of path.
func (m *mount) status() *pb.StorageMountStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := proto.CloneOf(m.st)
	for _, p := range slices.Sorted(maps.Keys(m.synced)) {
		st.Synced = append(st.Synced, m.synced[p].position())
	}
	return st
}

// setSynced records f as the Synced folder mounted at path, or, if f is
// nil, that none is.
func (m *mount) setSynced(path string, f *mirroredFolder) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if f == nil {
		delete(m.synced, path)
		return
	}
	m.synced[path] = f
}

// poke tells run it has work.
func (m *mount) poke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// want sets the folders w asks for, unless the mount is leaving or has them
// already. A folder to mount anew makes the mount PENDING at once: the
// answer to the Sync that asks for it never says READY before it is mounted,
// so its container isn't started without it.
func (m *mount) want(w wantedMount) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leaving || slices.EqualFunc(m.folders, w.folders, sameFolder) {
		return
	}
	for _, f := range w.folders {
		if !slices.ContainsFunc(m.folders, func(old wantedFolder) bool { return sameMount(old, f) }) {
			m.pend()
			break
		}
	}
	m.folders = w.folders
	m.gen++
	m.poke()
}

// sharesLeft makes the mount PENDING if a folder of it is on one of the
// shares whose IDs are ids, whose mounts are released: as want does, the
// answer to the Sync that releases them doesn't say READY, and nor does a
// step that found them ready before.
func (m *mount) sharesLeft(ids []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leaving {
		return
	}
	for _, f := range m.folders {
		if f.remote != nil && slices.Contains(ids, f.remote.GetShare().GetId()) {
			m.pend()
			m.gen++
			m.poke()
			return
		}
	}
}

// pend makes the mount PENDING. m.mu is held.
func (m *mount) pend() {
	m.st.State, m.st.Detail, m.st.Shares = pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING, "", nil
}

// leave releases the mount: it is RELEASING until run has let it go.
func (m *mount) leave() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.leaving = true
	m.st.State, m.st.Detail, m.st.Shares = pb.StorageMountState_STORAGE_MOUNT_STATE_RELEASING, "", nil
	m.poke()
}

// set sets the mount's state, its detail, and the shares it can't use,
// unless it is leaving: then it is RELEASING.
func (m *mount) set(state pb.StorageMountState, detail string, shares []*pb.StorageShareProblem) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leaving {
		return
	}
	m.st.State, m.st.Detail, m.st.Shares = state, detail, shares
}

// ready makes the mount READY, unless it is leaving, or its folders or
// their shares' mounts have changed since gen, when step read the ones it
// found ready: want or sharesLeft has poked run to step again. It is READY
// since now if a folder has been mounted anew, as every folder is at first;
// otherwise since it was before.
func (m *mount) ready(gen uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leaving || m.gen != gen {
		return
	}
	if m.mountedAnew {
		m.st.ReadySince = timestamppb.Now()
	}
	m.mountedAnew = false
	m.st.State, m.st.Detail, m.st.Shares = pb.StorageMountState_STORAGE_MOUNT_STATE_READY, "", nil
}

// run mounts and unmounts as the mount is wanted, until it has been left
// out and let go: every Local folder's server has ended. A Remote folder
// whose share's session breaks makes the mount FAILED until the share is
// mounted afresh, once its containers have let go of it. So does a Synced
// folder that broke, as a call couldn't be logged: it is unmounted, and
// mounted afresh once its server has ended, with a new log.
func (m *mount) run() {
	for {
		done, again := m.step()
		if done {
			break
		}
		var retry <-chan time.Time
		if again {
			retry = time.After(retryPause)
		}
		select {
		case <-m.wake:
		case <-retry:
		}
	}
	m.removeContainerDir()
}

// step does what the mount's state asks now. It reports whether the mount
// has been let go, and whether to step again after retryPause.
func (m *mount) step() (done, again bool) {
	m.mu.Lock()
	folders, gen, leaving := m.folders, m.gen, m.leaving
	m.mu.Unlock()
	for path, p := range m.mounted {
		select {
		case <-p.ended:
			m.unmounted(path, p)
			continue
		default:
		}
		if p.unmounting {
			continue
		}
		var broken error
		if p.mirrored != nil {
			broken = p.mirrored.problem()
		}
		if !leaving && p.serves(folders) && broken == nil {
			continue
		}
		if err := detach(p.point, m.c.log); err != nil {
			m.c.log.Warn("storage: a mount not wanted is still mounted", "container", m.container, "path", path, "err", err)
			again = true
			continue
		}
		p.unmounting = true
		if broken != nil {
			p.broken = &failure{detail: "can't log " + path, err: broken}
		}
	}
	if leaving {
		return len(m.mounted) == 0, again
	}
	for _, w := range folders {
		if w.remote != nil {
			ready, f := m.shareReady(w)
			switch {
			case f != nil:
				m.failed(f)
				return false, true
			case !ready:
				m.set(pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING, "", nil)
				return false, true
			}
			continue
		}
		p := m.mounted[w.path]
		if p != nil && p.unmounting {
			// Mounted again once the old mount has ended.
			if p.broken != nil {
				m.failed(p.broken)
				return false, true
			}
			m.set(pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING, "", nil)
			return false, again
		}
		if p != nil {
			if p.mirrored != nil {
				p.mirrored.setMirrors(w.synced.GetMirrors())
			}
			continue
		}
		wait, f := m.mountPath(w)
		switch {
		case f != nil:
			m.failed(f)
			return false, true
		case wait != nil:
			m.waiting(wait)
			return false, true
		}
	}
	m.ready(gen)
	return false, again
}

// shareReady reports whether the Remote folder w is ready: its share is
// mounted, and its subfolder is a folder there. If it isn't, f says why, or
// is nil while the share is still to be mounted.
func (m *mount) shareReady(w wantedFolder) (ready bool, f *failure) {
	s := m.c.shareMount(w.remote.GetShare().GetId())
	if s == nil {
		return false, nil
	}
	st := s.status()
	if st.files == nil {
		return false, st.failure
	}
	if sub := w.remote.GetSubfolder(); sub != "" {
		if err := checkSubfolder(st.files, w.remote.GetShare(), sub); err != nil {
			return false, shareFailure(w.remote.GetShare(), err)
		}
	}
	if m.shareGens[w.path] != st.gen {
		m.shareGens[w.path] = st.gen
		m.mountedAnew = true
	}
	return true, nil
}

// checkSubfolder returns nil if sub, a path in share sh with / between
// names, is a folder there, as files, its backend, has it, and otherwise why
// not, in a few words for the page.
func checkSubfolder(files fileServer, sh *pb.StorageShare, sub string) error {
	resp := files.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: sub})
	errno := syscall.Errno(resp.GetErrno())
	switch {
	case errno == 0 && resp.GetAttr().GetMode()&syscall.S_IFMT == syscall.S_IFDIR:
		return nil
	case errno == 0 || errno == syscall.ENOENT || errno == syscall.ENOTDIR:
		return &shareProblem{words: "no folder " + sub + " in " + sh.GetName(), cause: fmt.Errorf("storage: LSTAT %s: %v", sub, errno)}
	}
	if broken := files.problem(); broken != nil {
		return broken
	}
	return &shareProblem{words: "can't open " + sub + " in " + sh.GetName(), cause: fmt.Errorf("storage: LSTAT %s: %w", sub, errno)}
}

// failed makes the mount FAILED, as f says. f's error is logged whenever
// the mount's detail or share problem changes.
func (m *mount) failed(f *failure) {
	var shares []*pb.StorageShareProblem
	if f.share != nil {
		shares = []*pb.StorageShareProblem{f.share}
	}
	m.mu.Lock()
	changed := m.st.State != pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED || m.st.Detail != f.detail ||
		!slices.EqualFunc(m.st.Shares, shares, func(a, b *pb.StorageShareProblem) bool { return proto.Equal(a, b) })
	m.mu.Unlock()
	if changed {
		m.c.log.Warn("storage: a mount failed: "+f.detail, "container", m.container, "err", f.err)
	}
	m.set(pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, f.detail, shares)
}

// waiting makes the mount PENDING, as wait says. Its error is logged
// whenever the mount's detail changes.
func (m *mount) waiting(wait *waitError) {
	m.mu.Lock()
	changed := m.st.State != pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING || m.st.Detail != wait.detail
	m.mu.Unlock()
	if changed {
		m.c.log.Info("storage: a mount waits: "+wait.detail, "container", m.container, "why", wait.err)
	}
	m.set(pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING, wait.detail, nil)
}

// mountPath mounts the Local or Synced folder w at its mount point: its
// folder in the data directory, made, 0700, if it isn't there; for a Synced
// folder, this node's copy, logged and mirrored (openMirroredFolder). If it
// can't, it returns why; or what it waits for, while the copy is open
// elsewhere on this node, as the daemon's MirrorServer keeps it until it
// lets go after this node became the folder's owner, or while its takeover
// waits (waitError).
func (m *mount) mountPath(w wantedFolder) (wait *waitError, f *failure) {
	dir := nodefiles.LocalFolder(m.c.dir, m.container, w.path)
	if w.synced != nil {
		dir = nodefiles.SyncedFolder(m.c.dir, m.container, w.path)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, &failure{detail: "can't make the folder for " + w.path, err: fmt.Errorf("storage: %w", err)}
	}
	local, err := openFolder(dir, m.c.handles)
	if err != nil {
		return nil, &failure{detail: "can't open the folder for " + w.path, err: fmt.Errorf("storage: %w", err)}
	}
	var files fileServer = local
	var mirrored *mirroredFolder
	if w.synced != nil {
		logDir := nodefiles.SyncedLog(m.c.dir, m.container, w.path)
		if mirrored, err = openMirroredFolder(local, logDir, m.container, w.path, w.synced, m.c.h3, m.c.calls, m.c.clock, m.c.log, m.poke); err != nil {
			closeErr := local.close()
			if wait, ok := errors.AsType[*waitError](err); ok && closeErr == nil {
				return wait, nil
			}
			if errors.Is(err, errCopyInUse) && closeErr == nil {
				return &waitError{detail: "copy in use", err: err}, nil
			}
			return nil, &failure{detail: "can't open the log of " + w.path, err: errors.Join(err, closeErr)}
		}
		files = mirrored
	}
	point := nodefiles.MountPoint(m.c.dir, m.container, w.path)
	server, err := mountAt(point, files, mountOptions{}, m.c.log)
	if err != nil {
		return nil, &failure{detail: "can't set up the folder for " + w.path, err: errors.Join(err, files.close())}
	}
	p := &mountedPath{folder: w, point: point, server: server, files: files, mirrored: mirrored, ended: make(chan struct{})}
	m.mounted[w.path] = p
	if mirrored != nil {
		m.setSynced(w.path, mirrored)
	}
	m.mountedAnew = true
	go func() {
		server.Wait()
		close(p.ended)
		m.poke()
	}()
	return nil, nil
}

// unmounted forgets the mount of path, whose server has ended: it closes the
// folder it served, and removes the mount point, unless it went as the mount
// was detached.
func (m *mount) unmounted(path string, p *mountedPath) {
	delete(m.mounted, path)
	if p.mirrored != nil {
		m.setSynced(path, nil)
	}
	err := p.files.close()
	if rmErr := os.Remove(p.point); !errors.Is(rmErr, os.ErrNotExist) {
		err = errors.Join(err, rmErr)
	}
	if err != nil {
		m.c.log.Warn("storage: a mount ended, and wasn't cleared away", "container", m.container, "path", path, "err", err)
	}
}

// removeContainerDir removes the folder of the container's mount points,
// once they are gone.
func (m *mount) removeContainerDir() {
	dir := filepath.Join(nodefiles.MountsDir(m.c.dir), m.container)
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		m.c.log.Warn("storage: the folder of a container's mount points wasn't removed", "container", m.container, "err", err)
	}
}
