package mutate

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// A room lets floor in whatever the machine says, more only while the machine has room, and never
// more than ceiling.
func TestARoomTakesMoreOnlyWhileTheMachineHasRoom(t *testing.T) {
	var spare atomic.Bool
	r := &room{floor: 2, ceiling: 3, spare: spare.Load, pace: time.Millisecond, freed: make(chan struct{})}
	ctx := t.Context()
	for range 2 {
		if err := r.enter(ctx); err != nil {
			t.Fatal(err)
		}
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := r.enter(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a third entered with the floor full and no room: %v", err)
	}
	spare.Store(true)
	if err := r.enter(ctx); err != nil {
		t.Fatal(err)
	}
	short, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := r.enter(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a fourth entered past the ceiling: %v", err)
	}
	// One leaving lets one waiting in.
	entered := make(chan error)
	go func() { entered <- r.enter(ctx) }()
	r.leave()
	if err := <-entered; err != nil {
		t.Fatal(err)
	}
}

// A fixed room is n at once, whatever the machine.
func TestAFixedRoomIsNAtOnce(t *testing.T) {
	r := fixedRoom(1)
	if err := r.enter(t.Context()); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := r.enter(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a second entered a room of one: %v", err)
	}
}

func TestProcsRunningIsReadFromProcStat(t *testing.T) {
	n, ok := procsRunning([]byte("cpu  1 2 3\nprocs_running 7\nprocs_blocked 0\n"))
	if !ok || n != 7 {
		t.Fatalf("procsRunning = %d, %v; want 7, true", n, ok)
	}
	if _, ok := procsRunning([]byte("cpu  1 2 3\n")); ok {
		t.Fatal("a /proc/stat with no procs_running read as one")
	}
}

// The first refusal is the answer, and the asking it ends stops: an importer that would take
// minutes is not waited for once another refused the edit.
func TestTheFirstRefusalAnswersAndStopsTheRest(t *testing.T) {
	var stopped atomic.Bool
	started := time.Now()
	answer, err := first(t.Context(), 3, func(ctx context.Context, i int) (Answer, error) {
		switch i {
		case 0:
			return Answer{Outcome: Survived}, nil
		case 1:
			return Answer{Outcome: Killed}, nil
		}
		select {
		case <-ctx.Done():
			stopped.Store(true)
			return Answer{}, ctx.Err()
		case <-time.After(time.Minute):
			return Answer{Outcome: Survived}, nil
		}
	})
	if err != nil || answer.Outcome != Killed {
		t.Fatalf("first = %v, %v; want the refusal", answer.Outcome, err)
	}
	if !stopped.Load() || time.Since(started) > 10*time.Second {
		t.Fatalf("the slow one was not stopped before the answer (%s)", time.Since(started))
	}
	answer, err = first(t.Context(), 2, func(context.Context, int) (Answer, error) {
		return Answer{Outcome: Survived}, nil
	})
	if err != nil || answer.Outcome != Survived {
		t.Fatalf("every one survived, and first = %v, %v", answer.Outcome, err)
	}
}

// An edit's tests go in processes no longer than the longest of them: one that takes a minute is
// not waited for before the tests that take a second, nor they one after another behind it.
func TestAnEditsTestsArePackedNoLongerThanTheLongest(t *testing.T) {
	dir := t.TempDir()
	u := NewUnbroken()
	u.recordTests(dir, map[string]time.Duration{
		"TestMinute": time.Minute, "TestHalf": 30 * time.Second, "TestThird": 20 * time.Second,
		"TestTen": 10 * time.Second, "TestSecond": time.Second,
	})
	got := u.packed(dir, []string{"TestSecond", "TestTen", "TestThird", "TestHalf", "TestMinute", "TestNew"})
	want := [][]string{{"TestMinute"}, {"TestHalf", "TestThird", "TestTen"}, {"TestSecond"}, {"TestNew"}}
	if len(got) != len(want) {
		t.Fatalf("packed = %v, want %v", got, want)
	}
	for i := range want {
		if !slices.Equal(got[i], want[i]) {
			t.Fatalf("packed = %v, want %v", got, want)
		}
	}
	if got := u.packed(dir, []string{}); len(got) != 0 {
		t.Fatalf("no test reaching an edit was packed into %v", got)
	}
}
