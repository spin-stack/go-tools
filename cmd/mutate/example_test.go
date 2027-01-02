package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/spin-stack/go-tools/internal/gittest"
)

// The example the site shows (site/src/content/docs/mutate.mdx) is this command run over
// testdata/example: a change whose tests execute every statement it adds, and one edit of it they let
// through; then the test that answers it, and nothing let through. The site reads the code and
// both outputs from testdata, so what it says mutate prints is what mutate printed here.
// UPDATE_GOLDEN=1 writes the outputs.
func TestTheExampleTheSiteShows(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the tests of a module of its own, once for each edit")
	}
	// Absolute: the run is made from inside the repository.
	goldens, err := filepath.Abs(filepath.Join("testdata", "example"))
	require.NoError(t, err)
	repo, put := example(t)
	mutate := func(golden string, status int) {
		got, out, _ := mutateIn(t, repo, "-base", "HEAD~1", "-j", "1")
		assert.Equal(t, status, got, "%s", out)
		assert.Regexp(t, "(?m)^mutate: (each test process in a cgroup of its own under /|test memory measured from /proc; )", out,
			"a run says how it holds the tests' memory")
		assert.Contains(t, out, "\nmutate: the tests asked the longest in all\n", "a run says where its time went")
		said := abridged(out)
		path := filepath.Join(goldens, golden)
		if os.Getenv("UPDATE_GOLDEN") != "" {
			require.NoError(t, os.WriteFile(path, []byte(said), 0o600))
		}
		want, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, string(want), said, "mutate printed what %s does not say: UPDATE_GOLDEN=1 rewrites it, and the site's mutate page shows it", path)
	}
	// What the page opens with: the tests execute every statement, and still let an edit through.
	cover := exec.Command("go", "test", "-cover", "./...")
	cover.Dir = repo
	out, err := cover.CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.Contains(t, string(out), "coverage: 100.0% of statements")
	mutate("survived.txt", 1)
	put("answer/limiter_test.go", "limiter_test.go")
	mutate("answered.txt", 0)
}

// A gate run again over the same code asks its tests only about the edits the cache does not
// hold as refused.
func TestACacheAsksOnlyWhatARunOverTheSameCodeDidNot(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the tests of a module of its own, once for each edit")
	}
	repo, put := example(t)
	put("answer/limiter_test.go", "limiter_test.go")
	cache := t.TempDir()
	args := []string{"-base", "HEAD~1", "-j", "1", "-cache", cache}

	status, out, _ := mutateIn(t, repo, args...)
	assert.Equal(t, 0, status, "%s", out)
	assert.Contains(t, out, fmt.Sprintf("mutate: 0 refused by a run over the same code already (%s); asking about 2\n", cache))
	assert.Contains(t, out, "mutate: 2 refused, 0 survived")

	status, out, _ = mutateIn(t, repo, args...)
	assert.Equal(t, 0, status, "%s", out)
	assert.Contains(t, out, fmt.Sprintf("mutate: 2 refused by a run over the same code already (%s); asking about 0\n", cache))
	assert.Contains(t, out, "mutate: 2 refused, 0 survived")
	assert.NotContains(t, out, "  refused   ", "an edit the cache holds is asked again")
}

// A push changes the code a refusal was read from, so the cache answers nothing of it; the edits
// are where they were, and each is asked first of the test that refused it before. The run says
// what its hints did.
func TestARunOverOtherCodeAsksTheTestsThatRefusedBefore(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the tests of a module of its own, once for each edit")
	}
	repo, put := example(t)
	put("answer/limiter_test.go", "limiter_test.go")
	cache := t.TempDir()
	args := []string{"-base", "HEAD~1", "-j", "1", "-cache", cache}

	status, out, _ := mutateIn(t, repo, args...)
	assert.Equal(t, 0, status, "%s", out)
	assert.Contains(t, out, "mutate: hints refused 0 edit(s) and missed 0, in 0s of hinted tests; 2 kept for the next run\n")

	tests, err := os.ReadFile(filepath.Join(repo, "limiter_test.go"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(repo, "limiter_test.go"), append(tests, "\n// Pushed again.\n"...), 0o600))
	status, out, _ = mutateIn(t, repo, args...)
	assert.Equal(t, 0, status, "%s", out)
	assert.Contains(t, out, fmt.Sprintf("mutate: 0 refused by a run over the same code already (%s); asking about 2\n", cache))
	assert.Regexp(t, `(?m)^mutate: hints refused 2 edit\(s\) and missed 0, in \d+s of hinted tests; 2 kept for the next run$`, out)
	assert.Regexp(t, `(?m)^  refused   .* \(by TestA\w+, as hinted\)$`, out)
	assert.Contains(t, out, "was not looked for in this run: .\n")
	assert.Contains(t, out, "mutate: 2 refused, 0 survived")
}

func TestAResourceLimitCannotPassTheGate(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux process accounting")
	}
	repo := t.TempDir()
	const memoryTest = `package %s

import (
	"os"
	"runtime"
	"testing"
	"time"
	%s
)

func TestClientFinishes(t *testing.T) {
	if os.Getenv("MUTATE_FIXTURE_LARGE_BASELINE") == "%s" || %s != 1 {
		pages := make([]byte, 192<<20)
		for offset := 0; offset < len(pages); offset += os.Getpagesize() {
			pages[offset] = 1
		}
		time.Sleep(300 * time.Millisecond)
		runtime.KeepAlive(pages)
	}
}
`
	files := map[string]string{
		"go.mod":                "module example.com/budget\n\ngo 1.24\n",
		"choice/choice.go":      "package choice\n\nfunc Ready() int64 { return 0 }\n",
		"client/client_test.go": fmt.Sprintf(memoryTest, "client", `"example.com/budget/choice"`, "client", "choice.Ready()"),
	}
	for path, content := range files {
		file := filepath.Join(repo, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
		require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
	}
	gittest.Run(t, repo, "init", "-q")
	gittest.Run(t, repo, "add", ".")
	gittest.Run(t, repo, "commit", "-qm", "baseline")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "choice/choice.go"),
		[]byte("package choice\n\nfunc Ready() int64 { return 1 }\n"), 0o600))

	args := []string{"-base", "HEAD", "-j", "1", "-max", "1", "-cache", t.TempDir()}
	t.Run("the baseline cannot finish", func(t *testing.T) {
		t.Setenv("MUTATE_FIXTURE_LARGE_BASELINE", "client")
		status, out, stderr := mutateIn(t, repo, append(slices.Clone(args), "-mem", "0.125")...)
		assert.Equal(t, 2, status, "%s\n%s", out, stderr)
		assert.Contains(t, stderr, "baseline for ./client is inconclusive")
		assert.Contains(t, stderr, "memory limit")
		assert.NotContains(t, stderr, "fails with nothing broken")
	})
	t.Run("only the mutant cannot finish", func(t *testing.T) {
		status, out, stderr := mutateIn(t, repo, append(slices.Clone(args), "-mem", "0.125")...)
		assert.Equal(t, 2, status, "%s\n%s", out, stderr)
		assert.Contains(t, out, "INCONCLUSIVE")
		assert.Regexp(t, `(?m)^mutate: \S+, \S+ of CPU$`, out, "a run that failed says where its time went too")
		assert.Contains(t, out, "alone: run the importers' tests", "the run that stopped at the limit is not in what the run cost")
		assert.NotContains(t, out, "  refused   ")
		assert.Contains(t, out, "memory limit")
		assert.Contains(t, stderr, "1 inconclusive edit")
	})
	t.Run("the test can finish", func(t *testing.T) {
		status, out, stderr := mutateIn(t, repo, append(slices.Clone(args), "-mem", "0.5")...)
		assert.Equal(t, 1, status, "%s\n%s", out, stderr)
		assert.Contains(t, out, "SURVIVED")
	})
	t.Run("coverage cannot finish", func(t *testing.T) {
		t.Setenv("MUTATE_FIXTURE_LARGE_BASELINE", "choice")
		require.NoError(t, os.WriteFile(filepath.Join(repo, "choice/choice_test.go"),
			[]byte(fmt.Sprintf(memoryTest, "choice", "", "choice", "Ready()")), 0o600))
		status, out, stderr := mutateIn(t, repo, append(slices.Clone(args), "-mem", "0.125")...)
		assert.Equal(t, 2, status, "%s\n%s", out, stderr)
		assert.Contains(t, stderr, "coverage baseline is inconclusive")
		assert.Contains(t, stderr, "TestClientFinishes")
		assert.NotContains(t, out, "  INCONCLUSIVE  ")
	})

}

// A change with nothing to break passes, and says why, rather than reading as a run that asked.
func TestAChangeWithNothingToBreakPasses(t *testing.T) {
	repo, _ := example(t)
	status, out, _ := mutateIn(t, repo, "-base", "HEAD")
	assert.Equal(t, 0, status, "%s", out)
	assert.Equal(t, "mutate: this change touches no Go file outside its tests; nothing to break.\n", out)

	limiter := filepath.Join(repo, "limiter.go")
	raw, err := os.ReadFile(limiter)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(limiter, append(raw, "\n// Nothing here runs.\n"...), 0o600))
	status, out, _ = mutateIn(t, repo, "-base", "HEAD")
	assert.Equal(t, 0, status, "%s", out)
	assert.Equal(t, "mutate: nothing in the 1 changed file(s) can be broken in a way that means anything.\n", out)
}

// An edit in a package with no tests is said, and does not fail the run: a package with no tests
// is a decision somebody made.
func TestAPackageWithNoTestsIsNamedAndDoesNotFail(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the tests of a module of its own")
	}
	repo, _ := example(t)
	require.NoError(t, os.Mkdir(filepath.Join(repo, "untested"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "untested", "less.go"),
		[]byte("package untested\n\nfunc Less(a, b int) bool { return a < b }\n"), 0o600))
	status, out, _ := mutateIn(t, repo, "-base", "HEAD")
	assert.Equal(t, 0, status, "%s", out)
	assert.Regexp(t, `mutate: 0 refused, 0 survived, 0 did not build, \d+ in packages with no tests\n  no tests in: untested\n`, out)
}

// With no -max, a change of more edits than twelve has twelve of them asked; and a run stopped
// once it has said so answers 130, what a shell answers for a process Ctrl+C ended.
func TestARunAsksTwelveEditsByDefaultAndAnInterruptStopsIt(t *testing.T) {
	repo := t.TempDir()
	gittest.Run(t, repo, "init", "-q")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/many\n\ngo 1.24\n"), 0o600))
	gittest.Run(t, repo, "add", ".")
	gittest.Run(t, repo, "commit", "-qm", "the module")
	var many strings.Builder
	many.WriteString("package many\n")
	for i := range 13 {
		fmt.Fprintf(&many, "\nfunc Less%d(a, b int) bool { return a < b }\n", i)
	}
	require.NoError(t, os.WriteFile(filepath.Join(repo, "many.go"), []byte(many.String()), 0o600))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stdout := &said{on: " planned across ", then: cancel}
	t.Chdir(repo)
	status := run(ctx, []string{"-base", "HEAD"}, stdout, &said{})
	assert.Equal(t, 130, status, "%s", stdout)
	assert.Regexp(t, `mutate: \d+ mutation\(s\) planned across 1 file\(s\); running 12\n`, stdout.String())
}

// Where nothing can be asked, the answer is 2, never 0: a gate that cannot run has not passed.
func TestARunThatCannotAskAnswersTwo(t *testing.T) {
	for _, args := range [][]string{
		{"-base", "HEAD"},
		{"-stale-exempts"},
		{"-exempts"},
		{"-shard", "0/2"},
		{"-shard", "3/2"},
		{"-shard", "1/2/3"},
		{"-no-such-flag"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			// No repository: the fence stops git's search at the temporary directory.
			status, out, errOut := mutateIn(t, t.TempDir(), args...)
			assert.Equal(t, 2, status, "%s%s", out, errOut)
			assert.NotEmpty(t, errOut, "a run that cannot ask says why")
		})
	}
}

// -stale-exempts fails on a reason over a line this tool never breaks, and passes the tree where
// every reason answers an edit.
func TestStaleExemptsFailsOnAReasonThatAnswersNoEdit(t *testing.T) {
	repo := t.TempDir()
	gittest.Run(t, repo, "init", "-q")
	write := func(name, source string) {
		require.NoError(t, os.WriteFile(filepath.Join(repo, name), []byte(source), 0o600))
		gittest.Run(t, repo, "add", name)
	}
	write("go.mod", "module example.com/exempt\n\ngo 1.24\n")
	write("less.go", "package exempt\n\nfunc less(a, b int) bool {\n\treturn a < b // mutate-exempt: held\n}\n")

	status, out, _ := mutateIn(t, repo, "-stale-exempts")
	assert.Equal(t, 0, status, "%s", out)
	assert.Equal(t, "OK: every mutate-exempt reason in 1 file(s) covers an edit this tool makes.\n", out)

	write("stale.go", "package exempt\n\n// mutate-exempt: over nothing\nvar answer = 42\n")
	status, out, _ = mutateIn(t, repo, "-stale-exempts")
	assert.Equal(t, 1, status, "%s", out)
	assert.True(t, strings.HasPrefix(out, "  stale.go:3\n\n1 mutate-exempt reason(s) above cover no edit"), "%s", out)

	write("broken.go", "package exempt\n\nfunc {\n")
	status, out, errOut := mutateIn(t, repo, "-stale-exempts")
	assert.Equal(t, 2, status, "a file that cannot be read is no answer: %s", out)
	assert.Contains(t, errOut, "broken.go")
}

// -exempts asks the tests about the edits mutate-exempt reasons cover, and fails on one a test
// refuses: the reason says no test can tell, and one does.
func TestExemptsFailsOnAReasonATestRefutes(t *testing.T) {
	repo := t.TempDir()
	gittest.Run(t, repo, "init", "-q")
	write := func(name, source string) {
		require.NoError(t, os.WriteFile(filepath.Join(repo, name), []byte(source), 0o600))
		gittest.Run(t, repo, "add", name)
	}
	write("go.mod", "module example.com/exempt\n\ngo 1.24\n")
	write("less.go", "package exempt\n\nfunc Less(a, b int) bool {\n\treturn a < b // mutate-exempt: held\n}\n\nfunc More(a, b int) bool {\n\treturn a > b\n}\n")
	write("less_test.go", "package exempt\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif !Less(1, 2) || Less(2, 2) || !More(2, 1) || More(2, 2) {\n\t\tt.Fatal(\"wrong\")\n\t}\n}\n")

	status, out, errOut := mutateIn(t, repo, "-exempts", "-shard", "3/3")
	assert.Equal(t, 0, status, "two edits are two pieces, dealt to the first two shares: %s%s", out, errOut)
	assert.Contains(t, out, "mutate: shard 3/3 holds 0 of the 2 edits\n")

	status, out, errOut = mutateIn(t, repo, "-exempts", "-shard", "1/1")
	assert.Equal(t, 1, status, "%s%s", out, errOut)
	assert.Contains(t, out, "mutate: shard 1/1 holds 2 of the 2 edits\n", "one share is every edit, and still says so")
	assert.Contains(t, out, "mutate: 2 mutation(s) planned across 1 file(s); running 2\n")
	assert.NotContains(t, out, "(More)", "only the edits under the reason")
	assert.True(t, strings.HasSuffix(out, "a test refused every one. Remove it:\n  less.go:4: < becomes >=\n"), "%s", out)

	// One edit under the reason survives the test: the reason is still its answer.
	write("less.go", "package exempt\n\nfunc Less(a, b int) bool {\n\treturn a < b && b < 10 // mutate-exempt: held\n}\n\nfunc More(a, b int) bool {\n\treturn a > b\n}\n")
	status, out, errOut = mutateIn(t, repo, "-exempts", "-max", "100")
	assert.Equal(t, 0, status, "%s%s", out, errOut)
	assert.Contains(t, out, "  refused   less.go:4 (Less): && becomes || (by TestLess)\n", "the refusal does not name its test")
	assert.Contains(t, out, "  SURVIVED  less.go:4 (Less): the result is its left side alone\n")
	assert.True(t, strings.HasSuffix(out, "OK: every mutate-exempt reason covers an edit no test refuses.\n"), "%s", out)

	write("less_test.go", "package exempt\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif !More(2, 1) || More(2, 2) {\n\t\tt.Fatal(\"wrong\")\n\t}\n}\n")
	status, out, errOut = mutateIn(t, repo, "-exempts")
	assert.Equal(t, 0, status, "%s%s", out, errOut)
	assert.True(t, strings.HasSuffix(out, "OK: every mutate-exempt reason covers an edit no test refuses.\n"), "%s", out)

	write("less.go", "package exempt\n\nfunc Less(a, b int) bool {\n\treturn a < b\n}\n\nfunc More(a, b int) bool {\n\treturn a > b\n}\n")
	status, out, _ = mutateIn(t, repo, "-exempts")
	assert.Equal(t, 0, status, "%s", out)
	assert.Equal(t, "mutate: no mutate-exempt reason in the 1 file(s) covers an edit; nothing to ask.\n", out)

	write("broken.go", "package exempt\n\nfunc {\n")
	status, out, errOut = mutateIn(t, repo, "-exempts")
	assert.Equal(t, 2, status, "a file that cannot be read is no answer: %s", out)
	assert.Empty(t, out)
	assert.Contains(t, errOut, "broken.go")
}

// A reason over an edit nothing can observe holds when the only test that fails with it in is an
// importer's that fails without it too: spin's sweep of every reason reported such reasons as
// refuted, one in five of those it reported (spin-stack/go-tools#237). Here caller's TestLoaded
// passes its baseline and fails on every run after; the edit is said to have failed a flaky test,
// and the reason is kept.
func TestExemptsKeepsAReasonOnlyAFlakyTestFails(t *testing.T) {
	repo := t.TempDir()
	runs := strconv.Quote(filepath.Join(t.TempDir(), "runs"))
	for name, body := range map[string]string{
		"go.mod":          "module example.com/sweep\n\ngo 1.24\n",
		"lib/lib.go":      "package lib\n\n// Ready is whether there is one.\nfunc Ready() bool {\n\tn := 1 // mutate-exempt: one is as ready as two\n\n\treturn n > 0\n}\n",
		"lib/lib_test.go": "package lib\n\nimport \"testing\"\n\nfunc TestRuns(t *testing.T) {\n\t_ = Ready()\n}\n",
		"caller/caller.go": "package caller\n\nimport \"example.com/sweep/lib\"\n\n// Ready is whether lib is.\n" +
			"func Ready() bool { return lib.Ready() }\n",
		"caller/caller_test.go": "package caller\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\n" +
			"func TestReady(t *testing.T) {\n\tif !Ready() {\n\t\tt.Fatal(\"not ready\")\n\t}\n}\n\n" +
			"func TestLoaded(t *testing.T) {\n\tf, err := os.OpenFile(" + runs + ", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)\n" +
			"\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n\t_, _ = f.WriteString(\".\")\n\t_ = f.Close()\n" +
			"\tif info, err := os.Stat(" + runs + "); err != nil || info.Size() > 1 {\n\t\tt.Fatal(\"fails once its first run is over\")\n\t}\n}\n",
	} {
		path := filepath.Join(repo, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}
	gittest.Run(t, repo, "init", "-q")
	gittest.Run(t, repo, "add", ".")

	status, out, errOut := mutateIn(t, repo, "-exempts", "-j", "1")
	assert.Equal(t, 0, status, "a reason only a flaky test fails was reported refuted: %s%s", out, errOut)
	assert.Contains(t, out, "  FLAKY     lib/lib.go:5 (Ready): 1 becomes 2 (./caller: TestLoaded fails without the edit too)\n")
	assert.Contains(t, out, "mutate: 0 refused, 0 survived, 0 did not build, 0 in packages with no tests\n"+
		"  1 marked FLAKY above failed only a test that failed for something else: refused by none\n")
	assert.True(t, strings.HasSuffix(out, "OK: every mutate-exempt reason covers an edit no test refuses.\n"), "%s", out)
}

// A -shard that is not i/n with 1 <= i <= n is refused before anything is listed or asked.
func TestAShardThatIsNotIOfNIsRefused(t *testing.T) {
	for _, s := range []string{"0/2", "3/2", "1/2/3", "x", "2"} {
		t.Run(s, func(t *testing.T) {
			status, out, errOut := mutateIn(t, t.TempDir(), "-shard", s)
			assert.Equal(t, 2, status, "%s%s", out, errOut)
			assert.Equal(t, "mutate: -shard \""+s+"\" is not i/n with 1 <= i <= n\n", errOut)
		})
	}
}

// example is a repository of testdata/example's base and change, one commit each, and put, which
// writes one of the example's files over the repository's.
func example(t *testing.T) (repo string, put func(from, to string)) {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("testdata", "example"))
	require.NoError(t, err)
	repo = t.TempDir()
	put = func(from, to string) {
		raw, err := os.ReadFile(filepath.Join(dir, from))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(repo, to), raw, 0o600))
	}
	// The machine's own git configuration has no say in what the example prints.
	gittest.Run(t, repo, "init", "-q")
	put("go.mod", "go.mod")
	put("base/limiter.go", "limiter.go")
	gittest.Run(t, repo, "add", ".")
	gittest.Run(t, repo, "commit", "-qm", "the limiter")
	put("change/limiter.go", "limiter.go")
	put("change/limiter_test.go", "limiter_test.go")
	gittest.Run(t, repo, "add", ".")
	gittest.Run(t, repo, "commit", "-qm", "Allow")
	return repo, put
}

// mutateIn is the command run in dir with args, as a repository runs it from its root: its exit
// status and what it printed to stdout and to stderr.
func mutateIn(t *testing.T, dir string, args ...string) (status int, stdout, stderr string) {
	t.Helper()
	t.Chdir(dir)
	var out, errOut said
	status = run(t.Context(), args, &out, &errOut)
	return status, out.String(), errOut.String()
}

// said is what a run printed to one stream: the edits are said as they are answered, from more
// than one goroutine. When a write holds on, then is called once.
type said struct {
	mu   sync.Mutex
	b    strings.Builder
	on   string
	then func()
}

func (s *said) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.then != nil && strings.Contains(string(p), s.on) {
		s.then()
		s.then = nil
	}
	return s.b.Write(p)
}

func (s *said) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// abridged is what a run says about the edits, without what differs from one run to the next:
// how it bounds the tests' memory, how its package was built, where the time went, the order the
// edits finished in - each is said as it is answered, and two answered at once are said in either
// order - and which test refused an edit, of two that do: the first to, of tests run side by side.
// They are sorted, so a survivor comes first.
func abridged(out string) string {
	var head, edits, tail []string
	verdict := false
	for line := range strings.SplitSeq(out, "\n") {
		switch {
		case verdict:
			tail = append(tail, line)
		case strings.Contains(line, " planned across "):
			head = append(head, line)
		case strings.HasPrefix(line, "  SURVIVED  "):
			edits = append(edits, line)
		case strings.HasPrefix(line, "  refused   "):
			if by := strings.LastIndex(line, " (by "); by >= 0 {
				line = line[:by]
			}
			edits = append(edits, line)
		case strings.HasPrefix(line, "mutate: ") && strings.Contains(line, " refused, "):
			verdict = true
			tail = append(tail, line)
		}
	}
	slices.Sort(edits)
	return strings.Join(slices.Concat(head, edits, tail), "\n")
}

// -text names the files of SQL a package embeds: their changed lines are broken and asked of the
// package's importers that read them, a file it names that no package embeds is said and left,
// and their mutate-exempt reasons are read by -stale-exempts and -exempts as Go's are.
func TestTextBreaksTheSQLAPackageEmbeds(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the tests of a module of its own")
	}
	repo := t.TempDir()
	gittest.Run(t, repo, "init", "-q")
	write := func(name, source string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(repo, name), []byte(source), 0o600))
		gittest.Run(t, repo, "add", name)
	}
	write("go.mod", "module example.com/m\n\ngo 1.24\n")
	write("schema/schema.go", "package schema\n\nimport \"embed\"\n\n//go:embed allow\nvar Allow embed.FS\n\nvar Name = \"schema\"\n")
	// An importer that never names Allow, whose test fails whatever is broken: asked about an
	// edit of what Allow embeds, it would fail the run.
	write("reader/reader.go", "package reader\n\nimport \"example.com/m/schema\"\n\nvar _ = schema.Name\n")
	write("reader/reader_test.go", "package reader\n\nimport \"testing\"\n\nfunc TestNever(t *testing.T) { t.Fatal(\"never passes\") }\n")
	write("schema/allow/pending.txt", "drop column public.t.a\n")
	write("migrate/migrate.go", "package migrate\n\nimport (\n\t\"io/fs\"\n\n\t\"example.com/m/schema\"\n)\n\n"+
		"func Rule() string {\n\tb, _ := fs.ReadFile(schema.Allow, \"allow/pending.txt\")\n\treturn string(b)\n}\n")
	write("migrate/migrate_test.go", "package migrate\n\nimport (\n\t\"strings\"\n\t\"testing\"\n)\n\nfunc TestTheRule(t *testing.T) {\n"+
		"\tif !strings.Contains(Rule(), \"fill column public.t.b b > 1\\n\") {\n\t\tt.Fatalf(\"the rule is %q\", Rule())\n\t}\n}\n")
	gittest.Run(t, repo, "commit", "-qm", "base")
	write("schema/allow/pending.txt", "drop column public.t.a\nfill column public.t.b b > 1\n")
	write("schema/notes/todo.txt", "a = 1\n")

	status, out, _ := mutateIn(t, repo, "-base", "HEAD")
	assert.Equal(t, 0, status, "%s", out)
	assert.Equal(t, "mutate: this change touches no Go file outside its tests; nothing to break.\n", out, "SQL was broken with no -text")

	status, out, errOut := mutateIn(t, repo, "-base", "HEAD", "-text", "schema/*/*.txt")
	assert.Equal(t, 0, status, "%s%s", out, errOut)
	assert.Contains(t, out, "mutate: schema/notes/todo.txt is of -text, but no package embeds it: no test can be asked about it\n")
	assert.Contains(t, out, "mutate: 2 mutation(s) planned across 2 file(s); running 2\n")
	assert.Contains(t, out, "  refused   schema/allow/pending.txt:2 (fill column public.t.b): > becomes >= (by ./migrate: TestTheRule)\n")
	assert.Contains(t, out, "mutate: 2 refused, 0 survived, 0 did not build, 0 in packages with no tests\n")

	gittest.Run(t, repo, "commit", "-qm", "the fill")
	status, out, _ = mutateIn(t, repo, "-base", "HEAD", "-text", "schema/*/*.txt")
	assert.Equal(t, 0, status, "%s", out)
	assert.Equal(t, "mutate: this change touches no Go file outside its tests, nor SQL -text names; nothing to break.\n", out)

	write("schema/allow/pending.txt", "drop column public.t.a\n# mutate-exempt: no test reads the bound\nfill column public.t.b b > 1\n# mutate-exempt: over nothing\n")
	status, out, _ = mutateIn(t, repo, "-stale-exempts", "-text", "schema/allow/*.txt")
	assert.Equal(t, 1, status, "%s", out)
	assert.True(t, strings.HasPrefix(out, "  schema/allow/pending.txt:4\n\n1 mutate-exempt reason(s) above cover no edit"), "%s", out)

	status, out, errOut = mutateIn(t, repo, "-exempts", "-text", "schema/*/*.txt")
	assert.Equal(t, 1, status, "%s%s", out, errOut)
	assert.Contains(t, out, "mutate: schema/notes/todo.txt is of -text, but no package embeds it: no test can be asked about it\n")
	assert.True(t, strings.HasSuffix(out, "a test refused every one. Remove it:\n  schema/allow/pending.txt:2: 1 becomes 2; > becomes >=\n"), "%s", out)
}
