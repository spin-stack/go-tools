package mutate

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAnEditWithoutImportersDoesNotAskTheCurrentPackage(t *testing.T) {
	bin := t.TempDir()
	const goList = `#!/bin/sh
case "$2" in
  -f) ;;
  *) echo 'go must only list the target package' >&2; exit 1 ;;
esac
case "$3" in
  *TestGoFiles*) echo tests ;;
  *) echo 'go list would discover the current package' >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(goList), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	answer, err := Run(t.Context(), Mutation{File: filepath.Join(t.TempDir(), "package.go")}, Asked{Timeout: "1m", Reaching: []string{}})
	if err != nil || answer.Outcome != Survived {
		t.Fatalf("a run with no applicable tests asked another package: %+v, %v", answer, err)
	}
}

// An edit in a package whose coverage could not be measured is asked of every test, not of none:
// no coverage is not knowing which tests reach the line, and a test that reaches nothing is only
// what a measurement says.
func TestAnEditWithNoCoverageIsAskedOfEveryTest(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":       "module example.com/nocover\n\ngo 1.24\n",
		"code.go":      "package nocover\n\nfunc Double(n int) int {\n\treturn n + n\n}\n",
		"code_test.go": "package nocover\n\nimport \"testing\"\n\nfunc TestDouble(t *testing.T) {\n\tif Double(2) != 4 {\n\t\tt.Fatal(\"not doubled\")\n\t}\n}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := Plan(filepath.Join(dir, "code.go"), map[int]bool{4: true})
	if err != nil || len(plan) == 0 {
		t.Fatalf("plan: %v, %v", plan, err)
	}
	for i := range plan {
		plan[i].ID = i + 1
	}
	s, err := Schemata(t.Context(), dir, plan, t.TempDir())
	if err != nil || s.Binary == "" || len(s.Built) == 0 {
		t.Fatalf("schema: %+v, %v", s, err)
	}
	p := pkgRun{dir: dir, timeout: "2m", ceiling: 2 * time.Minute, slots: NewSlots(t.TempDir(), 1)}
	for _, m := range s.Built {
		if got, err := p.built(t.Context(), m, s, func(Mutation) ([]string, error) { return nil, nil }); err != nil || got.Outcome != Killed {
			t.Errorf("%s: %v (%v) with no coverage, want refused by the test nobody measured", m, got, err)
		}
	}
}

// An edit that flips the only exit of a loop that appends has it allocate for ever: its tests are
// stopped at the bound and the edit is inconclusive, in the package's binary and built
// alone, where the build and the test run each have the bound. The fixture releases its memory
// after a second if the bound fails.
func TestAnEditThatAllocatesForEverIsInconclusive(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"go.mod": "module example.com/grows\n\ngo 1.24\n",
		"code.go": "package grows\n\nimport (\n\t\"path\"\n\t\"time\"\n)\n\nfunc Ancestors(dir string) []string {\n\tvar out []string\n" +
			"\tfor d := path.Dir(path.Clean(dir)); len(out) < 1<<24; d = path.Dir(d) {\n\t\tout = append(out, d)\n" +
			"\t\tif d == \"/\" {\n\t\t\treturn out\n\t\t}\n\t}\n\ttime.Sleep(time.Second)\n\treturn nil\n}\n",
		"code_test.go": "package grows\n\nimport \"testing\"\n\nfunc TestAncestors(t *testing.T) {\n" +
			"\tif got := Ancestors(\"/srv\"); len(got) != 1 {\n\t\tt.Fatalf(\"%d ancestors\", len(got))\n\t}\n}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if available() == 0 {
		t.Skip("no /proc/meminfo: nothing here is measured")
	}
	all, err := Plan(filepath.Join(dir, "code.go"), map[int]bool{12: true})
	if err != nil {
		t.Fatal(err)
	}
	// The loop's own edits are planned with its line too; the one that never leaves it is asked.
	plan := slices.DeleteFunc(all, func(m Mutation) bool { return m.What != "== becomes !=" })
	if len(plan) != 1 {
		t.Fatalf("no edit flips the loop's exit: %v", all)
	}
	plan[0].ID = 1
	// Unbounded, which builds what the package imports: on a cold cache that is the standard
	// library, compiled a package a core, which is no test's memory.
	if outcome, out := runTests(t, plan[0], Asked{Timeout: "2m"}); outcome != Survived {
		t.Fatalf("the package as it is was %v: %s", outcome, out)
	}
	memLimit = 256 << 20
	t.Cleanup(func() { memLimit = 0 })

	store := t.TempDir()
	cache := lookUp(t, store, plan)
	var said strings.Builder
	tally, err := RunAll(t.Context(), plan, nil, "2m", 1, nil, &said)
	if err == nil || !strings.Contains(err.Error(), "1 inconclusive edit") {
		t.Fatalf("a stopped test run returned %v", err)
	}
	if tally.Killed != 0 || len(tally.Inconclusive) != 1 || !strings.Contains(said.String(), "INCONCLUSIVE  "+plan[0].String()) ||
		!strings.Contains(said.String(), "memory limit") {
		t.Errorf("the edit stopped at its memory limit was not inconclusive: %s", said.String())
	}
	if err := cache.Keep(tally.Refused); err != nil {
		t.Fatal(err)
	}
	// A run given more memory, with the cache the first one left, asks the edit again.
	memLimit = 512 << 20
	lookUp(t, store, plan)
	memLimit = 256 << 20

	overlay, err := Overlay(plan[0], t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The package as it is, built and run the same way under the same bound, is let be: it is the
	// edit's loop that is stopped, not the go command and its compiler.
	if outcome, out := runTests(t, plan[0], Asked{Timeout: "2m"}); outcome != Survived {
		t.Fatalf("the package as it is was %v under the bound: %s", outcome, out)
	}
	if outcome, out := runTests(t, plan[0], Asked{Overlay: overlay, Timeout: "2m"}); outcome != Exceeded {
		t.Errorf("the edit built alone was %v, not stopped at its bound: %s", outcome, out)
	}
	// The process stopped for memory is gone once the kernel has reaped it.
	deadline := time.Now().Add(5 * time.Second)
	for left := running("grows.test"); len(left) > 0; left = running("grows.test") {
		if time.Now().After(deadline) {
			for _, p := range left {
				_ = p.Kill()
			}
			t.Fatal("the go command was stopped and its test binary left to run")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// lookUp is the cache in store as a run opens it, having asked it about plan, and fails t when it
// answers any of plan from a run before.
func lookUp(t *testing.T, store string, plan []Mutation) *Cache {
	t.Helper()
	cache, err := OpenCache(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, refused, err := cache.Known(t.Context(), plan, nil); err != nil || len(refused) > 0 {
		t.Fatalf("the cache answered an edit from a run before: %v %v", refused, err)
	}
	return cache
}

// running is every process whose program is called name: not one whose arguments name it.
func running(name string) []*os.Process {
	var out []*os.Process
	for pid := range processes() {
		cmdline, _ := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
		program, _, _ := strings.Cut(string(cmdline), "\x00")
		if filepath.Base(program) == name {
			if p, err := os.FindProcess(pid); err == nil {
				out = append(out, p)
			}
		}
	}
	return out
}

// A run lists each package once, however many of its edits it asks about: what go list reads, the
// package's files and where it is, no edit changes, and listing it for each edit was some 3,600 go
// lists over this repository's 107 files.
func TestARunListsEachPackageOnceForAllItsEdits(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":       "module example.com/once\n\ngo 1.24\n",
		"code.go":      "package once\n\nfunc Double(n int) int {\n\treturn n + n\n}\n",
		"code_test.go": "package once\n\nimport \"testing\"\n\nfunc TestDouble(t *testing.T) {\n\tif Double(2) != 4 {\n\t\tt.Fatal(\"not doubled\")\n\t}\n}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	listed := func() int {
		for _, c := range Costs() {
			if c.What == "listing" {
				return c.N
			}
		}
		return 0
	}
	cache := &listings{ctx: t.Context(), by: map[string]func() ([]byte, error){}}
	tree := NewTree(t.TempDir())
	ask := func() {
		t.Helper()
		answer, err := Run(t.Context(), Mutation{File: filepath.Join(dir, "code.go")}, Asked{Timeout: "1m", Tree: tree, listed: cache})
		if err != nil || answer.Outcome != Survived {
			t.Fatalf("the package as it is: %v, %v: %s", answer.Outcome, err, answer.Said)
		}
	}
	ask()
	first := listed()
	ask()
	ask()
	if got := listed() - first; got != 0 {
		t.Errorf("two more edits of a package already listed started %d more listings", got)
	}
}

// The test that refused an edit is the one the binary said failed last, of those it was asked to
// run - a test that runs another test binary prints that one's failures before its own - or, where
// it said none did, the one it was running when it stopped: code that exits the process, or panics
// in a goroutine of its own, leaves no --- FAIL line. A binary that stopped between tests names none.
func TestARefusalNamesTheTestThatStoppedTheBinary(t *testing.T) {
	for _, c := range []struct {
		name, out string
		only      []string
		test      string
	}{
		{"one failed", "=== RUN   TestA\n--- PASS: TestA (0.00s)\n=== RUN   TestB\n    b_test.go:9: wrong\n--- FAIL: TestB (0.00s)\nFAIL\n", nil, "TestB"},
		{"after another binary's", "=== RUN   TestB\n=== RUN   TestInner\n--- FAIL: TestInner (0.00s)\n--- FAIL: TestB (0.00s)\nFAIL\n", nil, "TestB"},
		{"of the tests asked", "=== RUN   TestB\n=== PAUSE TestB\n=== RUN   TestA\n--- FAIL: TestB (0.00s)\n--- FAIL: TestInner (0.00s)\n--- PASS: TestA (0.01s)\nFAIL\n", []string{"TestA", "TestB"}, "TestB"},
		{"one exited", "=== RUN   TestA\n--- PASS: TestA (0.00s)\n=== RUN   TestB\n=== RUN   TestB/sub\nfatal: gone\n", nil, "TestB"},
		{"between tests", "=== RUN   TestA\n--- PASS: TestA (0.00s)\nteardown failed\n", nil, ""},
		{"before any", "setup failed\n", nil, ""},
	} {
		if got := failedTest(c.out, c.only); got != c.test {
			t.Errorf("%s: %q named, not %q", c.name, got, c.test)
		}
	}
}

// A test asked again is asked alone, with the edit in and then without it, and refuses the edit
// only where it fails and then passes. A name the binary has no test of - another binary's, which
// a test printed after its own end - runs nothing and passes: the tests first asked are asked
// instead, and name the test. One that exited the binary, which leaves no end line, is its own.
func TestARefusalIsAskedAgainOfTheTestItNames(t *testing.T) {
	failed := func(test string) Answer {
		return Answer{Outcome: Killed, Said: "--- FAIL: " + test + " (0.00s)\n", Failure: Failure{Test: test}}
	}
	for _, c := range []struct {
		name, test string
		again      map[string]Answer
		want       Failure
		asks       string
	}{
		{"one it names", "TestB", map[string]Answer{"TestB": failed("TestB")}, Failure{"./caller", "TestB", Confirmed}, "again TestB, without TestB"},
		{"one it has no test of", "TestInner", map[string]Answer{"TestInner": {Outcome: Survived, Said: "testing: warning: no tests to run\nPASS\n"}, "TestA TestB": failed("TestB")},
			Failure{"./caller", "TestB", Confirmed}, "again TestInner, again TestA TestB, without TestA TestB"},
		{"one that exited", "TestB", map[string]Answer{"TestB": {Outcome: Killed, Said: "=== RUN   TestB\nfatal: gone\n", Failure: Failure{Test: "TestB"}}},
			Failure{"./caller", "TestB", Confirmed}, "again TestB, without TestB"},
	} {
		var asks []string
		ask := func(how string, answers map[string]Answer) func(context.Context, []string) (Answer, error) {
			return func(_ context.Context, only []string) (Answer, error) {
				asks = append(asks, how+" "+strings.Join(only, " "))
				if answer, ok := answers[strings.Join(only, " ")]; ok {
					return answer, nil
				}
				return Answer{Outcome: Survived, Said: "--- PASS: TestB (0.00s)\n"}, nil
			}
		}
		got, err := confirm(t.Context(), failed(c.test), "./caller", []string{"TestA", "TestB"}, ask("again", c.again), ask("without", nil))
		if err != nil {
			t.Fatal(err)
		}
		if got.Outcome != Killed || got.Failure != c.want || strings.Join(asks, ", ") != c.asks {
			t.Errorf("%s: %v by %+v, asked %q; want a refusal by %+v, asked %q", c.name, got.Outcome, got.Failure, asks, c.want, c.asks)
		}
	}
}
