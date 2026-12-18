package daemon

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/examples"
	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// sealCanary is a value these tests write in a workload record, and look for
// in a store's file: found there, it was kept plain.
const sealCanary = "seal-test-canary-41d8"

// probationKey is the store key of the probation setting, which is sealed.
var probationKey = store.Key{Kind: store.KindSetting, ID: records.SettingProbationSeconds}

// writeProbation has core, which leads, set the probation period to seconds.
func writeProbation(t *testing.T, core *Core, seconds string) {
	t.Helper()
	if err := core.Write(probationKey, encode(t, &pb.SettingRecord{Name: records.SettingProbationSeconds, Value: seconds})); err != nil {
		t.Fatal(err)
	}
}

// fileHolds reports whether the file at path holds b anywhere, in a live
// page or a free one.
func fileHolds(t *testing.T, path string, b []byte) bool {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Contains(raw, b)
}

// A node seals its store once it holds the current data key, and keeps it
// plain while it holds none: a promoted worker seals once its wrap arrives,
// and stops once the wrap is gone. Each refresh of the keyring wakes the
// sealing task.
func TestRefreshKeyringSetsSealer(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	if !first.Store().Sealing() {
		t.Fatal("the first node, which holds the current data key from init, does not seal its store")
	}
	worker, _ := newWorker(t, first, fake)
	promoteWorker(t, first, worker)
	if worker.Store().Sealing() {
		t.Fatal("the promoted worker seals its store before its wrap of the data key arrives")
	}
	deliverWrap(t, first, worker)
	if !worker.Store().Sealing() {
		t.Fatal("the promoted worker does not seal its store once its wrap of the data key arrived")
	}

	h := worker.held.Load()
	if _, err := h.store.Delete(h.hlc, wrapKeyFor(t, first, worker.ID())); err != nil {
		t.Fatal(err)
	}
	select {
	case <-worker.sealDue: // the wake of the last refresh
	default:
	}
	if err := worker.refreshKeyring(); err != nil {
		t.Fatal(err)
	}
	if worker.Store().Sealing() {
		t.Fatal("the node seals its store once its wrap of the data key is gone")
	}
	select {
	case <-worker.sealDue:
	default:
		t.Fatal("refreshKeyring did not wake the sealing task")
	}
}

// Bootstrap makes the store's first sealing, and the compaction it makes
// due, before the node runs: the first run's pass finds no compaction due,
// so it does not end the run and close the port that Init waited for.
func TestBootstrapCompactsTheFoundingStore(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	if due, err := core.Store().CompactionDue(); err != nil || due {
		t.Fatalf("CompactionDue once Bootstrap returned = %v, %v; want false", due, err)
	}
	if err := core.sealPass(core.held.Load()); err != nil {
		t.Fatalf("the first run's seal pass = %v, want nil: nothing to seal, and no compaction due", err)
	}
}

// A Bootstrap that fails once the compaction of the founding store has
// reopened it says what it was doing, and closes the store it reopened, as
// it does the one it made: nothing holds the store's file once it returns.
func TestBootstrapThatFailsAfterTheCompactionClosesTheStore(t *testing.T) {
	compact = func(path, tmp string) error {
		if err := store.Compact(path, tmp); err != nil {
			return err
		}
		// A current-data-key setting that does not decode: holding the
		// reopened store, which reads it (refreshKeyring), fails.
		s, err := store.Open(path)
		if err != nil {
			return err
		}
		latest, err := s.Latest()
		if err != nil {
			return errors.Join(err, s.Close())
		}
		_, err = s.Put(hlc.New(uuid.New(), clock.NewFake(start), latest), store.Key{Kind: store.KindSetting, ID: records.SettingCurrentDataKey}, []byte{0xff}, false)
		return errors.Join(err, s.Close())
	}
	t.Cleanup(func() { compact = store.Compact })
	dir := t.TempDir()
	core := newCore(t, dir, clock.NewFake(start))
	err := core.Bootstrap("first")
	if err == nil {
		t.Fatal("Bootstrap = nil, want the failure to hold the reopened store")
	}
	if want := "daemon: bootstrap: seal and compact the founding store: "; !strings.HasPrefix(err.Error(), want) {
		t.Errorf("Bootstrap = %v, want it to begin %q", err, want)
	}
	// bbolt locks the file while a store has it open: Open waits, then gives
	// up.
	s, err := store.Open(nodefiles.StorePath(dir))
	if err != nil {
		t.Fatalf("open the store once Bootstrap failed: %v; want no store left holding it", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

// A node that sealed its store opens it as it starts again: it loads its
// settings, sealed, the probation period among them, once it holds the data
// key from its wrap.
func TestRestartOpensSealedStore(t *testing.T) {
	fake := clock.NewFake(start)
	first, dir := bootstrapped(t, fake)
	writeProbation(t, first, "90")
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(nodefiles.StorePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Get(probationKey); !errors.Is(err, store.ErrNoSealer) {
		t.Errorf("the probation setting read with no sealer = %v, want ErrNoSealer: it is kept sealed", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	restarted := newCore(t, dir, fake)
	if got := restarted.probationPeriod(); got != 90*time.Second {
		t.Errorf("the restarted node's probation period = %v, want the 90s its store holds", got)
	}
	var holds bool
	err = restarted.WithStore(func(s *store.Store, kr *secrets.Keyring) error {
		var err error
		_, holds, err = kr.HeldCurrent(s)
		return err
	})
	if err != nil || !holds {
		t.Errorf("the restarted node holds the current data key: %v, %v; want true", holds, err)
	}
}

// A promoted worker's store starts with the cluster's workload records,
// plain, as it holds no data key yet. Once its wrap arrives, the sealing task
// seals them in place, and returns the compaction of the store: made, it
// leaves no plain value in the file, and the store reads as it did.
func TestSealStoreSealsAndCompacts(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	writeWorkload(t, first, "canary", append(examples.Hello(), "Environment=CANARY="+sealCanary+"\n"...))
	worker, dir := newWorker(t, first, fake)
	promoteWorker(t, first, worker)
	path := nodefiles.StorePath(dir)
	if !fileHolds(t, path, []byte(sealCanary)) {
		t.Fatal("the promoted worker's store does not keep the workload plain before its wrap arrives")
	}
	deliverWrap(t, first, worker)
	before, err := worker.Store().NewerThan(nil)
	if err != nil {
		t.Fatal(err)
	}

	// A task whose context has ended still makes its pass as it starts.
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	var change *roleChange
	if err := worker.sealStore(ended, worker.held.Load()); !errors.As(err, &change) || change.what != "compaction of the store" {
		t.Fatalf("sealStore = %v, want the compaction of the store", err)
	}
	if err := change.make(); err != nil {
		t.Fatal(err)
	}

	if fileHolds(t, path, []byte(sealCanary)) {
		t.Error("the compacted store's file still holds the workload's plain value")
	}
	if due, err := worker.Store().CompactionDue(); err != nil || due {
		t.Errorf("CompactionDue after the compaction = %v, %v; want false", due, err)
	}
	if !worker.Store().Sealing() {
		t.Error("the node does not seal the store it holds again after the compaction")
	}
	after, err := worker.Store().NewerThan(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Errorf("the compacted store reads %+v, want what it read before, %+v", after, before)
	}
}

// While a node compacts its store, it holds none, as a worker does; but it
// is no worker, and was neither removed nor has it stopped. WithStore, Auth,
// and a write that found the node leading before the store was released
// (writable), each refuse with an error that says the node is compacting
// its store, and that errors.Is reports as ErrNoStore, as the callers that
// handle a node that holds no store need. Once the compaction is done, each
// works again.
func TestNoStoreWhileCompactingSaysSo(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	inCompact, proceed := make(chan struct{}), make(chan struct{})
	var free sync.Once
	letGo := func() { free.Do(func() { close(proceed) }) }
	compact = func(path, tmp string) error {
		close(inCompact)
		<-proceed
		return store.Compact(path, tmp)
	}
	made := make(chan error, 1)
	var compaction sync.WaitGroup
	t.Cleanup(func() { letGo(); compaction.Wait(); compact = store.Compact })
	compaction.Go(func() { made <- core.compaction().make() })
	<-inCompact // the node released its store, and compacts it

	calls := map[string]func() error{
		"WithStore": func() error {
			return core.WithStore(func(*store.Store, *secrets.Keyring) error { return nil })
		},
		"Auth": func() error {
			_, err := core.Auth()
			return err
		},
		"writable": func() error {
			core.writeMu.Lock()
			defer core.writeMu.Unlock()
			_, err := core.writable()
			return err
		},
	}
	for call, f := range calls {
		if err := f(); !errors.Is(err, ErrNoStore) || !strings.Contains(err.Error(), "compacting its store") || strings.Contains(err.Error(), "worker") {
			t.Errorf("%s while the node compacts its store = %v; want ErrNoStore, saying the node is compacting its store", call, err)
		}
	}
	letGo()
	if err := <-made; err != nil {
		t.Fatal(err)
	}
	for call, f := range calls {
		if err := f(); err != nil {
			t.Errorf("%s once the compaction is done = %v, want nil", call, err)
		}
	}
}

// A node whose store keeps a value sealed, and whose own wrap of the data key
// no longer unwraps, does not start, whichever record it would read first:
// here a workload, in a cluster that never set its probation period, which
// the node reads no record for. The error names a record it cannot open,
// and the current data key.
func TestSealedStoreNoKeyFailsToLoad(t *testing.T) {
	fake := clock.NewFake(start)
	first, dir := bootstrapped(t, fake)
	writeWorkload(t, first, "sealed", examples.Hello())
	dk := currentKey(t, first)
	other, err := nodefiles.NewIdentity("other")
	if err != nil {
		t.Fatal(err)
	}
	// The node's own wrap of the current key, made with another wrapping key.
	k, wrap, err := secrets.WrapRecord(dk, first.ClusterFingerprint(), first.ID(), other.WrapKey.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Write(k, wrap); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	core, err := NewCore(testConfig(dir, fake))
	if err == nil {
		if err := core.Close(); err != nil {
			t.Error(err)
		}
		t.Fatal("NewCore on a sealed store with no usable wrap of the data key succeeded, want an error")
	}
	if name := "workload/sealed"; !errors.Is(err, store.ErrNoSealer) || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), dk.ID) {
		t.Fatalf("NewCore = %v, want ErrNoSealer naming %s and the current data key, %s", err, name, dk.ID)
	}
}
