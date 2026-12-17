package services

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/szatmary/homestead/internal/failurelog"
)

// dataSizeInterval is how often the services measure their data, which
// Status answers: a walk of every file they keep, too slow to make for
// each call.
const dataSizeInterval = 10 * time.Minute

// dataSize is how many bytes the files of the services' data hold, as
// they last measured it.
type dataSize struct {
	dir      string
	failures *failurelog.Log[struct{}]

	mu    sync.Mutex
	bytes *uint64 // nil until a measure works, and after one that failed
}

func newDataSize(dir string, log *slog.Logger) *dataSize {
	return &dataSize{dir: dir, failures: failurelog.New[struct{}](log, slog.LevelWarn, "")}
}

// run measures the data at once, then every dataSizeInterval, until ctx
// ends. A measure that fails is logged, once until one works again, and
// the size is unknown meanwhile.
func (d *dataSize) run(ctx context.Context) {
	tick := time.NewTicker(dataSizeInterval)
	defer tick.Stop()
	for {
		n, err := measure(ctx, d.dir)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			d.failures.Failed(struct{}{}, "services: measuring their data failed: its size is unknown until a measure works", err)
			d.set(nil)
		default:
			d.failures.Recovered(struct{}{}, "services: measuring their data works again")
			d.set(&n)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (d *dataSize) set(n *uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.bytes = n
}

// get returns the size the last measure found, or nil if none worked.
func (d *dataSize) get() *uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.bytes == nil {
		return nil
	}
	n := *d.bytes
	return &n
}

// measure returns the bytes the regular files under dir hold. A file or
// folder in it removed as the walk reaches it, as the copies change under
// it, is left out. The walk stops as ctx ends, with its error, at the next
// file or folder: a stop of the services waits for it (serve).
func measure(ctx context.Context, dir string) (uint64, error) {
	var total uint64
	err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, fs.ErrNotExist) && path != dir:
			return nil
		case err != nil:
			return err
		case !e.Type().IsRegular():
			return nil
		}
		fi, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		total += uint64(fi.Size())
		return nil
	})
	return total, err
}
