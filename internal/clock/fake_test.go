package clock

import (
	"testing"
	"testing/synctest"
	"time"
)

var start = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func TestAdvanceFiresTicker(t *testing.T) {
	f := NewFake(start)
	tk := f.NewTicker(2 * time.Second)
	defer tk.Stop()

	f.Advance(5 * time.Second)

	for i, want := range []time.Time{start.Add(2 * time.Second), start.Add(4 * time.Second)} {
		select {
		case got := <-tk.C():
			if !got.Equal(want) {
				t.Fatalf("tick %d = %v, want %v", i, got, want)
			}
		default:
			t.Fatalf("tick %d not delivered", i)
		}
	}
	select {
	case got := <-tk.C():
		t.Fatalf("unexpected third tick at %v", got)
	default:
	}
	if got := f.Now(); !got.Equal(start.Add(5 * time.Second)) {
		t.Fatalf("Now() = %v, want %v", got, start.Add(5*time.Second))
	}
}

func TestStoppedTickerDoesNotFire(t *testing.T) {
	f := NewFake(start)
	tk := f.NewTicker(time.Second)
	tk.Stop()

	f.Advance(3 * time.Second)

	select {
	case <-tk.C():
		t.Fatal("stopped ticker fired")
	default:
	}
}

func TestAfterFiresOnceWhenDue(t *testing.T) {
	f := NewFake(start)
	ch := f.After(10 * time.Second)

	f.Advance(9 * time.Second)
	select {
	case <-ch:
		t.Fatal("timer fired early")
	default:
	}

	f.Advance(time.Second)
	select {
	case got := <-ch:
		if !got.Equal(start.Add(10 * time.Second)) {
			t.Fatalf("fired at %v, want %v", got, start.Add(10*time.Second))
		}
	default:
		t.Fatal("timer did not fire")
	}
}

func TestAfterHasRoomForOneValue(t *testing.T) {
	if got := cap(NewFake(start).After(time.Second)); got != 1 {
		t.Fatalf("After channel capacity = %d, want 1", got)
	}
}

func TestAfterNonPositiveDeliversImmediately(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		f := NewFake(start)
		select {
		case got := <-f.After(d):
			if !got.Equal(start) {
				t.Fatalf("After(%v) delivered %v, want %v", d, got, start)
			}
		default:
			t.Fatalf("After(%v) did not deliver before any Advance", d)
		}
	}
}

// TestSimultaneousTimersFireInCreationOrder parks a receiver on two timers due
// at the same instant: the send that reaches it first is the one fired first.
func TestSimultaneousTimersFireInCreationOrder(t *testing.T) {
	for range 20 {
		synctest.Test(t, func(t *testing.T) {
			f := NewFake(start)
			first, second := f.After(time.Second), f.After(time.Second)
			winner := make(chan string, 1)
			go func() {
				select {
				case <-first:
					winner <- "first"
				case <-second:
					winner <- "second"
				}
			}()
			synctest.Wait() // the receiver is parked on both channels

			f.Advance(time.Second)

			if got := <-winner; got != "first" {
				t.Fatalf("the %s timer fired first, want the first one created", got)
			}
		})
	}
}

func TestAdvanceNegativePanics(t *testing.T) {
	f := NewFake(start)
	defer func() {
		msg, _ := recover().(string)
		if msg != "clock: negative duration for Advance; use Set to move the wall time backwards" {
			t.Fatalf("panic = %q, want the negative-Advance message", msg)
		}
	}()
	f.Advance(-time.Second)
}

func TestSetBackwards(t *testing.T) {
	f := NewFake(start)
	earlier := start.Add(-time.Hour)

	f.Set(earlier)

	if got := f.Now(); !got.Equal(earlier) {
		t.Fatalf("Now() = %v, want %v", got, earlier)
	}
}

// Elapsed follows Advance only: a jump of the wall time, either way,
// doesn't move it.
func TestElapsedFollowsAdvanceNotSet(t *testing.T) {
	f := NewFake(start)
	before := f.Elapsed()
	f.Advance(3 * time.Second)
	if got := f.Elapsed() - before; got != 3*time.Second {
		t.Fatalf("after Advance(3s), Elapsed moved %v, want 3s", got)
	}
	f.Set(start.Add(-time.Hour))
	f.Set(start.Add(24 * time.Hour))
	if got := f.Elapsed() - before; got != 3*time.Second {
		t.Fatalf("after the wall time jumped back and ahead, Elapsed moved %v since the start, want 3s", got)
	}
}

func TestSetDoesNotFireTimers(t *testing.T) {
	f := NewFake(start)
	ch := f.After(time.Second)

	f.Set(start.Add(time.Hour))

	select {
	case <-ch:
		t.Fatal("a wall-clock jump fired a timer; timers follow elapsed time only")
	default:
	}
}
