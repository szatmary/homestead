package rootfolder

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Lock waits for as long as it is told to, and gets the lock as soon as it is
// free.
func TestLockWaits(t *testing.T) {
	f := Folder{Dir: filepath.Join(t.TempDir(), "root"), Owner: uint32(os.Getuid())}
	unlock, err := f.Lock("lock", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, wait := range []time.Duration{0, 150 * time.Millisecond} {
		begun := time.Now()
		if _, err := f.Lock("lock", wait); !errors.Is(err, ErrLocked) || time.Since(begun) < wait {
			t.Errorf("Lock of what is locked, waiting %v = %v, after %v", wait, err, time.Since(begun))
		}
	}
	for _, wait := range []time.Duration{time.Minute, Forever} {
		got := make(chan error, 1)
		var next func() error
		go func() {
			var err error
			next, err = f.Lock("lock", wait)
			got <- err
		}()
		select {
		case err := <-got:
			t.Fatalf("Lock of what is locked, waiting %v = %v at once", wait, err)
		case <-time.After(150 * time.Millisecond):
		}
		if err := unlock(); err != nil {
			t.Fatal(err)
		}
		if err := <-got; err != nil {
			t.Fatalf("Lock once it is free, waiting %v = %v", wait, err)
		}
		unlock = next
	}
}
