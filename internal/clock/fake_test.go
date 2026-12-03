package clock

import (
	"testing"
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

func TestSetBackwards(t *testing.T) {
	f := NewFake(start)
	earlier := start.Add(-time.Hour)

	f.Set(earlier)

	if got := f.Now(); !got.Equal(earlier) {
		t.Fatalf("Now() = %v, want %v", got, earlier)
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
