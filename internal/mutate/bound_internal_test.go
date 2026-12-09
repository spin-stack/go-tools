package mutate

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The memory free is MemAvailable's, in bytes; a meminfo without it, or with one unreadable, is
// none, which bounds nothing.
func TestTheMemoryFreeIsMemAvailable(t *testing.T) {
	meminfo := "MemTotal:       32554040 kB\nMemFree:         1234567 kB\nMemAvailable:   12345678 kB\nBuffers:          102400 kB\n"
	if got := memAvailable([]byte(meminfo)); got != 12345678<<10 {
		t.Errorf("MemAvailable of 12345678 kB read as %d bytes", got)
	}
	for _, meminfo := range []string{"", "MemTotal:       32554040 kB\n", "MemAvailable:   lots kB\n"} {
		if got := memAvailable([]byte(meminfo)); got != 0 {
			t.Errorf("%q read as %d bytes free", meminfo, got)
		}
	}
}

// A process's parent and memory are counted from the last parenthesis, whatever its name holds,
// and its memory in pages; a line cut short, or with a field that is no number, is no process.
func TestAProcessIsReadFromItsStat(t *testing.T) {
	stat := "4242 (a) (b c) S 17 4242 4242 0 -1 4194560 100 0 0 0 5 3 0 0 20 0 8 0 1000 2000000 300 18446744073709551615\n"
	if p, ok := parseStat([]byte(stat), 4096); !ok || p != (process{ppid: 17, rss: 300 * 4096}) {
		t.Errorf("read as %+v, %v; want parent 17 and 300 pages", p, ok)
	}
	shortest := "1 (x) S 1 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 7"
	if p, ok := parseStat([]byte(shortest), 1); !ok || p.rss != 7 {
		t.Errorf("a stat that ends at its memory read as %+v, %v", p, ok)
	}
	for _, stat := range []string{
		"",
		"1 (x) S 1 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0",
		"1 (x) S parent 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 7",
		"1 (x) S 1 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 pages",
	} {
		if p, ok := parseStat([]byte(stat), 1); ok {
			t.Errorf("%q read as %+v", stat, p)
		}
	}
}

// Every job is held to its share of the memory free when the run starts, the build beside them
// taking one share more, or to what it is given; a negative is no bound.
func TestEachJobIsHeldToItsShareOfTheMemory(t *testing.T) {
	t.Cleanup(func() { testProcs, memLimit = 0, 0 })
	free := available()
	if free == 0 {
		t.Skip("no /proc/meminfo: there is no share to take")
	}
	Share(1, 0)
	// One job and the build beside it: half each. What is free moves while this runs; a tenth of
	// it is far from the other half.
	if diff := memLimit - free/2; diff < -free/10 || diff > free/10 {
		t.Errorf("one job is held to %s, with %s free", gib(memLimit), gib(free))
	}
	Share(3, 5<<30)
	if memLimit != 5<<30 {
		t.Errorf("a job given 5 GiB is held to %s", gib(memLimit))
	}
	Share(3, -1)
	if memLimit != 0 {
		t.Errorf("a job given no bound is held to %s", gib(memLimit))
	}
}

// A tree is its root and everything under it, and holds what they all hold: go test's binary is
// the go command's child. A loop of parents, which a pid reused while /proc is read can make, is
// walked once.
func TestATreeIsEverythingUnderItsRoot(t *testing.T) {
	procs := map[int]process{
		10: {ppid: 1, rss: 100},
		11: {ppid: 10, rss: 20},
		12: {ppid: 11, rss: 3},
		20: {ppid: 1, rss: 1000},
	}
	tree, rss := treeOf(procs, 10)
	slices.Sort(tree)
	if !slices.Equal(tree, []int{10, 11, 12}) || rss != 123 {
		t.Errorf("the tree under 10 is %v, holding %d", tree, rss)
	}
	procs[10] = process{ppid: 12, rss: 100}
	tree, rss = treeOf(procs, 10)
	slices.Sort(tree)
	if !slices.Equal(tree, []int{10, 11, 12}) || rss != 123 {
		t.Errorf("a loop of parents walked as %v, holding %d", tree, rss)
	}
	if tree, rss := treeOf(procs, 99); len(tree) != 1 || rss != 0 {
		t.Errorf("a process gone since it was listed walked as %v, holding %d", tree, rss)
	}
}

func TestAMemoryStopNamesItsLimit(t *testing.T) {
	t.Cleanup(func() { memLimit = 0 })
	memLimit = 3 << 30
	if got := memoryStop(); got != "memory limit (3.0 GiB)" {
		t.Errorf("memory stop is named %q", got)
	}
}

// A cancelled run stops a test process with everything under it, one started with an environment
// of its own too, which no mark finds once the test process ends.
func TestACancelledTestStopsWhatItStarted(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc: a process's children cannot be read")
	}
	t.Cleanup(func() { testCgroup = "" })
	testCgroup = ""
	pidFile := filepath.Join(t.TempDir(), "child")
	ctx, cancel := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, "sh", "-c", `env -i sleep 300 & echo $! > "$0"; wait`, pidFile)
	// A child left running holds the output open; without this Wait waits for it, and the child is
	// gone by its own end before it is looked for.
	cmd.WaitDelay = time.Second
	done := make(chan error, 1)
	go func() {
		_, _, err := bounded("a test", cmd, nil)
		done <- err
	}()
	var child int
	for deadline := time.Now().Add(10 * time.Second); child == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the test process never started its child")
		}
		raw, _ := os.ReadFile(pidFile)
		child, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
	}
	// No mark finds this child once it is out of the tree, so this test ends it, however it ends.
	t.Cleanup(func() {
		if p, err := os.FindProcess(child); err == nil {
			_ = p.Kill()
		}
	})
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a cancelled test process ended as if it had run")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat("/proc/" + strconv.Itoa(child)); err != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the test process's child outlived it")
		}
	}
}

// What a process says on either stream is what bounded answers, and what its tap reads as it is
// said: the build's errors that name an edit's line, and the -test.v lines a test is timed by.
func TestWhatAProcessSaysIsAnsweredAndTapped(t *testing.T) {
	var tapped strings.Builder
	out, _, err := bounded("a test", exec.CommandContext(t.Context(), "sh", "-c", "echo out; echo err >&2"), &tapped)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "out\nerr\n" || tapped.String() != "out\nerr\n" {
		t.Errorf("answered %q and tapped %q, not both streams", out, tapped.String())
	}
	if out, _, _ := bounded("a test", exec.CommandContext(t.Context(), "sh", "-c", "echo out; echo err >&2"), nil); string(out) != "out\nerr\n" {
		t.Errorf("with no tap, answered %q", out)
	}
}

// A process that leaves a child holding its output is answered once it ends, not once the child
// does: a test's server left running, which a stop of its tree does not find once it has left it.
func TestAProcessIsAnsweredOnceItEndsWhatItLeftRunning(t *testing.T) {
	t.Cleanup(func() { testCgroup = "" })
	testCgroup = ""
	pidFile := filepath.Join(t.TempDir(), "child")
	started := time.Now()
	out, _, err := bounded("a test", exec.CommandContext(t.Context(), "sh", "-c", `(sleep 3; echo child-finished) & echo $! > "$0"; echo done`, pidFile), nil)
	if pid, readErr := os.ReadFile(pidFile); readErr == nil {
		if n, convErr := strconv.Atoi(strings.TrimSpace(string(pid))); convErr == nil {
			if p, findErr := os.FindProcess(n); findErr == nil {
				_ = p.Kill()
			}
		}
	}
	if took := time.Since(started); err != nil || string(out) != "done\n" || took > 10*time.Second {
		t.Errorf("answered %q, %v after %s, waiting on what it left", out, err, took)
	}
}

// What a run may take is no more than any cgroup above it has left under its memory.max: a slice
// held to 80% of the machine is the bound of every scope in it, which has none of its own.
func TestARunTakesNoMoreThanItsCgroupsLeave(t *testing.T) {
	root := t.TempDir()
	write := func(rel, name, body string) {
		t.Helper()
		dir := filepath.Join(root, rel)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("gate.slice", "memory.max", "1000")
	write("gate.slice", "memory.current", "300")
	write("gate.slice/run.scope", "memory.max", "max")
	write("gate.slice/run.scope", "memory.current", "100")
	write("gate.slice/capped.scope", "memory.max", "800")
	write("gate.slice/capped.scope", "memory.current", "0")
	write("big.slice", "memory.max", "5000")
	write("big.slice", "memory.current", "0")
	write("big.slice/tight.scope", "memory.max", "400")
	write("big.slice/tight.scope", "memory.current", "150")
	write("over.slice", "memory.max", "100")
	write("over.slice", "memory.current", "150")
	write("free.slice", "memory.max", "max")
	write("free.slice", "memory.current", "10")

	for _, c := range []struct {
		self string
		left int64
		ok   bool
	}{
		{"0::/gate.slice/run.scope\n", 700, true},    // the slice's limit holds the scope that has none
		{"0::/gate.slice/capped.scope\n", 700, true}, // a slice with less left than its scope's own limit
		{"0::/gate.slice\n1:memory:/x\n", 0, false},  // more than one hierarchy: not read
		{"0::/big.slice/tight.scope\n", 250, true},   // the least of every level
		{"0::/over.slice\n", 0, true},                // past its limit, as the kernel lets it be a moment: nothing left
		{"0::/free.slice\n", 0, false},               // max is no limit
		{"0::/gone.scope\n", 0, false},               // nothing to read
		{"1:memory:/x\n0::/gate.slice\n", 0, false},  // cgroup v1 or a hybrid: not read
	} {
		left, ok := cgroupLeft(root, []byte(c.self))
		if left != c.left || ok != c.ok {
			t.Errorf("%q: %d, %v; want %d, %v", c.self, left, ok, c.left, c.ok)
		}
	}
}
