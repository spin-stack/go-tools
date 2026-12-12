package mutate

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// enters is whether r lets one more in within d: a room that wrongly holds one back fails a test
// in d, and does not hang it.
func enters(r *room, d time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	err := r.enter(ctx)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		panic(err)
	}
	return err == nil
}

const (
	now   = time.Second            // long enough for one let in at once
	never = 100 * time.Millisecond // long enough to see one held back
)

// A room lets floor in whatever the machine says, more only while the machine has room, and never
// more than ceiling.
func TestARoomTakesMoreOnlyWhileTheMachineHasRoom(t *testing.T) {
	var spare atomic.Bool
	r := &room{floor: 2, ceiling: 3, spare: spare.Load, pace: time.Millisecond, freed: make(chan struct{})}
	for range 2 {
		if !enters(r, now) {
			t.Fatal("the floor was not let in with the machine full")
		}
	}
	if enters(r, never) {
		t.Fatal("one past the floor was let in with the machine full")
	}
	spare.Store(true)
	if !enters(r, now) {
		t.Fatal("one past the floor was not let in with the machine spare")
	}
	if enters(r, never) {
		t.Fatal("one past the ceiling was let in")
	}
	// One leaving lets one waiting in.
	entered := make(chan bool)
	go func() { entered <- enters(r, now) }()
	r.leave()
	if !<-entered {
		t.Fatal("one left, and the one waiting was not let in")
	}
}

// One waiting past the floor is let in once the machine has room, with nobody leaving.
func TestAWaiterIsLetInOnceTheMachineHasRoom(t *testing.T) {
	var spare atomic.Bool
	r := &room{floor: 1, ceiling: 2, spare: spare.Load, pace: time.Millisecond, freed: make(chan struct{})}
	if !enters(r, now) {
		t.Fatal("the floor was not let in")
	}
	entered := make(chan bool)
	go func() { entered <- enters(r, now) }()
	time.Sleep(20 * time.Millisecond)
	spare.Store(true)
	if !<-entered {
		t.Fatal("the machine had room, and the one waiting was not let in")
	}
}

// Past the floor one is let in a pace apart: one just started is not running yet, and the machine
// reads as idle to every waiter at once.
func TestPastTheFloorOneIsLetInAPaceApart(t *testing.T) {
	r := &room{floor: 1, ceiling: 10, spare: func() bool { return true }, pace: time.Hour, freed: make(chan struct{})}
	for range 2 {
		if !enters(r, now) {
			t.Fatal("the floor and one past it were not let in")
		}
	}
	if enters(r, never) {
		t.Fatal("a second past the floor was let in within the pace")
	}
}

// A fixed room is n at once, whatever the machine.
func TestAFixedRoomIsNAtOnce(t *testing.T) {
	r := fixedRoom(1)
	if !enters(r, now) {
		t.Fatal("a room of one let nobody in")
	}
	if enters(r, never) {
		t.Fatal("a second entered a room of one")
	}
}

// A machine's room of no floor still lets one in, and one at a time where its ceiling is no more.
func TestAMachinesRoomLetsOneInAtLeast(t *testing.T) {
	r := machineRoom(0, 0)
	if !enters(r, now) {
		t.Fatal("a room of no floor let nobody in")
	}
	if enters(r, never) {
		t.Fatal("a room of no ceiling let a second in")
	}
}

// -j 0 is the machine's: half its cores at once, more while it has room, and never past twice
// its cores. -j n is n.
func TestSlotsAreTheMachinesOrN(t *testing.T) {
	s := NewSlots(t.TempDir(), 0)
	if s.room.floor != max(runtime.NumCPU()/2, 1) || s.room.ceiling != max(2*runtime.NumCPU(), s.room.floor) || s.room.spare == nil {
		t.Errorf("-j 0 is a room of %d to %d, want %d to %d by the machine",
			s.room.floor, s.room.ceiling, max(runtime.NumCPU()/2, 1), 2*runtime.NumCPU())
	}
	s = NewSlots(t.TempDir(), 1)
	if s.room.floor != 1 || s.room.ceiling != 1 || s.room.spare != nil {
		t.Errorf("-j 1 is a room of %d to %d, want 1", s.room.floor, s.room.ceiling)
	}
}

// A tree is no other process's while one holds it, and is used again once given back: a tree is
// a copy of the module, made once.
func TestATreeIsHeldByOneAndUsedAgain(t *testing.T) {
	s := NewSlots(t.TempDir(), 3)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var first, again, outer, inner *Tree
	if err := s.with(ctx, func(tree *Tree) { first = tree }); err != nil {
		t.Fatal(err)
	}
	if err := s.with(ctx, func(tree *Tree) {
		outer = tree
		if err := s.with(ctx, func(tree *Tree) { inner = tree }); err != nil {
			t.Error(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.with(ctx, func(tree *Tree) { again = tree }); err != nil {
		t.Fatal(err)
	}
	if outer == inner {
		t.Fatal("two processes were given one tree")
	}
	if outer != first || again != outer {
		t.Fatal("a tree given back was not used again")
	}
	outer.wrote["x"], inner.wrote["y"] = true, true
	if got := s.Wrote(); !slices.Equal(got, []string{"x", "y"}) {
		t.Fatalf("Wrote = %v, want what every tree had written", got)
	}
}

// A place taken by with is given back once f is done, and none is taken where ctx ended first.
func TestARoomsPlaceIsGivenBackAfterWith(t *testing.T) {
	r := fixedRoom(1)
	ctx, cancel := context.WithTimeout(t.Context(), now)
	defer cancel()
	ran := 0
	for range 2 {
		if err := r.with(ctx, func() { ran++ }); err != nil {
			t.Fatalf("a room of one, given back, let nobody in: %v", err)
		}
	}
	ended, end := context.WithCancel(t.Context())
	end()
	if err := r.with(ended, func() { ran++ }); err == nil {
		t.Fatal("with ran for a context that had ended")
	}
	if ran != 2 {
		t.Fatalf("f ran %d times, want 2", ran)
	}
}

// A machine has room while no more threads are runnable than its cores, counting the one that
// asked, and where a test process is bounded, while one more at its bound fits.
func TestAMachineHasRoomWhileItsCoresAndMemoryDo(t *testing.T) {
	stat := func(n string) []byte { return []byte("cpu  1 2 3\nprocs_running " + n + "\nprocs_blocked 0\n") }
	free := func(n int64) func() int64 { return func() int64 { return n } }
	for _, c := range []struct {
		what  string
		stat  []byte
		free  int64
		limit int64
		want  bool
	}{
		{"as many runnable as cores", stat("8"), 0, 0, true},
		{"one more runnable than cores", stat("9"), 0, 0, false},
		{"no procs_running", []byte("cpu  1 2 3\n"), 0, 0, false},
		{"no /proc/stat", nil, 0, 0, false},
		{"room for one more at its bound", stat("1"), 3, 2, true},
		{"memory for exactly one more", stat("1"), 2, 2, false},
		{"no memory bound", stat("1"), 0, 0, true},
		{"a bound of a byte, and none free", stat("1"), 0, 1, false},
	} {
		if got := spareIn(c.stat, 8, free(c.free), c.limit); got != c.want {
			t.Errorf("%s: spare = %v, want %v", c.what, got, c.want)
		}
	}
	if n, ok := procsRunning([]byte("procs_running x\n")); ok {
		t.Errorf("procs_running x read as %d", n)
	}
}

// The first refusal is the answer, and the asking it ends stops: an importer that would take
// seconds is not waited for once another refused the edit.
func TestTheFirstRefusalAnswersAndStopsTheRest(t *testing.T) {
	var stopped atomic.Bool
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
		case <-time.After(3 * time.Second):
			return Answer{Outcome: Survived}, nil
		}
	})
	if err != nil || answer.Outcome != Killed {
		t.Fatalf("first = %v, %v; want the refusal", answer.Outcome, err)
	}
	if !stopped.Load() {
		t.Fatal("the slow one was not stopped before the answer")
	}
	answer, err = first(t.Context(), 2, func(context.Context, int) (Answer, error) {
		return Answer{Outcome: Survived}, nil
	})
	if err != nil || answer.Outcome != Survived {
		t.Fatalf("every one survived, and first = %v, %v", answer.Outcome, err)
	}
}

// A test that ran past its allowance leaves the edit inconclusive only where no other refused it:
// one hung by the edit while another's test refused it is a refusal.
func TestARefusalOutranksAStop(t *testing.T) {
	answer, err := first(t.Context(), 3, func(_ context.Context, i int) (Answer, error) {
		switch i {
		case 0:
			return Answer{Outcome: TimedOut}, nil
		case 1:
			<-time.After(50 * time.Millisecond)
			return Answer{Outcome: Killed}, nil
		}
		return Answer{Outcome: Survived}, nil
	})
	if err != nil || answer.Outcome != Killed {
		t.Fatalf("first = %v, %v; want the refusal", answer.Outcome, err)
	}
	answer, err = first(t.Context(), 2, func(_ context.Context, i int) (Answer, error) {
		if i == 0 {
			return Answer{Outcome: Survived}, nil
		}
		return Answer{Outcome: TimedOut, RanPast: "TestSlow"}, nil
	})
	if err != nil || answer.Outcome != TimedOut || answer.RanPast != "TestSlow" {
		t.Fatalf("first = %+v, %v; want the stop, none refusing", answer, err)
	}
}

// An edit's tests go in processes no longer than the longest of them: one that takes a minute is
// not waited for before the tests that take a second, nor they one after another behind it.
func TestAnEditsTestsArePackedNoLongerThanTheLongest(t *testing.T) {
	dir := t.TempDir()
	u := NewUnbroken()
	u.recordTests(dir, map[string]time.Duration{
		"TestMinute": time.Minute, "TestHalf": 30 * time.Second, "TestThird": 20 * time.Second,
		"TestTen": 10 * time.Second, "TestSecond": time.Second, "TestInstant": 0,
	})
	got := u.packed(dir, []string{"TestSecond", "TestTen", "TestThird", "TestHalf", "TestMinute", "TestInstant", "TestNew"})
	want := [][]string{{"TestMinute", "TestInstant"}, {"TestHalf", "TestThird", "TestTen"}, {"TestSecond"}, {"TestNew"}}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("packed = %v, want %v", got, want)
	}
	if got := u.packed(dir, []string{}); len(got) != 0 {
		t.Fatalf("no test reaching an edit was packed into %v", got)
	}
}

// An edit that does not build is answered so before any test runs: here asking the importer
// would have run its tests with nothing broken first, which fail, and the run would have failed
// over a test the edit never reached.
func TestAnEditThatDoesNotBuildAsksNoTest(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":          "module example.com/nobuild\n\ngo 1.24\n",
		"lib/lib.go":      "package lib\n\nfunc Double(n int) int {\n\treturn n + n\n}\n",
		"lib/lib_test.go": "package lib\n\nimport \"testing\"\n\nfunc TestNothing(t *testing.T) {}\n",
		"use/use.go":      "package use\n\nimport \"example.com/nobuild/lib\"\n\nfunc Four() int { return lib.Double(2) }\n",
		"use/use_test.go": "package use\n\nimport \"testing\"\n\nfunc TestBroken(t *testing.T) {\n\tt.Fatal(\"broken regardless\")\n}\n",
		"edit/lib.go":     "package lib\n\nfunc Double(n int) int {\n\treturn \"a\" - \"b\"\n}\n",
	} {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	overlay := filepath.Join(dir, "overlay.json")
	replace, err := json.Marshal(map[string]map[string]string{"Replace": {
		filepath.Join(dir, "lib", "lib.go"): filepath.Join(dir, "edit", "lib.go"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overlay, replace, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	answer, err := Run(t.Context(), Mutation{File: filepath.Join(dir, "lib", "lib.go")}, Asked{
		Overlay: overlay, Timeout: "1m", Reaching: []string{}, Importers: []string{"./use"},
		baselines: &importerBaselines{ctx: t.Context(), byDir: map[string]func() importerBaseline{}, ceiling: time.Minute, unbroken: NewUnbroken()},
	})
	if err != nil || answer.Outcome != Unbuildable {
		t.Fatalf("Run = %v, %v; want the edit not to build, and no test asked", answer.Outcome, err)
	}
}
