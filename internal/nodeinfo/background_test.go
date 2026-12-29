package nodeinfo

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/szatmary/homestead/internal/clock"
)

// A read runs beside its caller, once in each interval, and its result, a
// value or an error, stands until the next.
func TestBackgroundTakesTheLastResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := clock.NewFake(time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC))
		reads, failure := 0, error(nil)
		b := newBackground(clk, time.Minute, func(context.Context) (int, error) {
			reads++
			return reads, failure
		})
		want := func(value int, err error) {
			t.Helper()
			if got, gotErr := b.latest(t.Context()); got != value || gotErr != err {
				t.Fatalf("latest = %d, %v; want %d, %v", got, gotErr, value, err)
			}
			synctest.Wait()
		}
		want(0, nil) // no read has ended
		want(1, nil)
		clk.Advance(59 * time.Second)
		want(1, nil)
		failure = errors.New("read failed")
		clk.Advance(time.Second)
		want(1, nil) // starts the second read
		want(2, failure)
		if reads != 2 {
			t.Fatalf("%d reads, want 2", reads)
		}
	})
}

// A source that blocks holds up nobody, is read once at a time, and its last
// result goes once it is too old, until the read ends after all.
func TestBackgroundOfASourceThatBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := clock.NewFake(time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC))
		reads, release := 0, make(chan struct{})
		b := newBackground(clk, time.Minute, func(context.Context) (int, error) {
			reads++
			<-release // whatever happens to the context, as a stuck system call does
			return reads, nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		for range 3 {
			if got, err := b.latest(ctx); got != 0 || err != nil {
				t.Fatalf("latest before a read has ended = %d, %v; want nothing yet", got, err)
			}
			clk.Advance(time.Minute)
		}
		clk.Advance(time.Second)
		cancel()
		if got, err := b.latest(ctx); got != 0 || err == nil || !strings.Contains(err.Error(), "3m0s") {
			t.Fatalf("latest of a source stuck for over 3 minutes = %d, %v; want an error that says so", got, err)
		}
		synctest.Wait()
		if reads != 1 {
			t.Fatalf("%d reads at once, want 1", reads)
		}
		close(release)
		synctest.Wait()
		if got, err := b.latest(t.Context()); got != 1 || err != nil {
			t.Fatalf("latest once the read ended = %d, %v; want its result", got, err)
		}
		synctest.Wait()
	})
}

// Pools and drives that can't be read never hold up a sample. Nothing is said
// of either until the first read has had its time; then the pools are
// unavailable, the drives are left out, and both are logged.
func TestSampleWithBlockedPoolsAndDrives(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC))
	s := NewSampler(noGPU{}, clk)
	release := make(chan struct{})
	defer close(release)
	s.pools = newBackground(clk, poolInterval, func(context.Context) ([]Pool, error) { <-release; return nil, nil })
	s.drives = newBackground(clk, driveInterval, func(context.Context) ([]DriveTemperature, error) { <-release; return nil, nil })

	first, unreadable, err := s.Sample(t.Context())
	if err != nil || first.PoolsUnavailable || unreadable.Other[poolsReading] != nil || unreadable.Other[drivesReading] != nil {
		t.Fatalf("first sample = %+v, %v, %v; want no word of the pools and drives", first.Details, unreadable, err)
	}
	clk.Advance(max(poolInterval, driveInterval)*missedReads + time.Second)
	later, unreadable, err := s.Sample(t.Context())
	if err != nil || !later.PoolsUnavailable || unreadable.Other[poolsReading] == nil || unreadable.Other[drivesReading] == nil {
		t.Fatalf("a later sample = %+v, %v, %v; want the pools unavailable, and why both weren't read", later.Details, unreadable, err)
	}
}

// A sample has the pools and drives as they were last read.
func TestSampleHasTheLastPoolsAndDrives(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := clock.NewFake(time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC))
		s := NewSampler(noGPU{}, clk)
		pools, drives := []Pool{{Name: "pool1", Health: "ONLINE"}}, []DriveTemperature{{"sda", 32}}
		s.pools = newBackground(clk, poolInterval, func(context.Context) ([]Pool, error) { return pools, nil })
		s.drives = newBackground(clk, driveInterval, func(context.Context) ([]DriveTemperature, error) { return drives, nil })
		if _, _, err := s.Sample(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		got, _, err := s.Sample(t.Context())
		if err != nil || !reflect.DeepEqual(got.Pools, pools) || !reflect.DeepEqual(got.Sensors.Drives, drives) {
			t.Fatalf("sample = %+v, %v; want %+v and %+v", got.Details, err, pools, drives)
		}
	})
}
