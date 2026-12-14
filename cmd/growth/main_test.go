package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/spin-stack/go-tools/internal/gittest"
)

// The command runs git, and a git of it that misses its repository - a mutant - finds the
// checkout's: fenced first, it finds none (internal/gittest).
func TestMain(m *testing.M) {
	gittest.Fence()
	os.Exit(m.Run())
}

// spin's areas and files, the first repository held to this.
var spin = []string{
	"-areas", "internal/controlplane,internal/runner,internal,cmd,dashboard,hack",
	"-ext", ".go,.ts,.tsx",
	"-tests", `_test\.go$|\.(test|spec)\.tsx?$|(^|/)(e2e|testdata)/`,
	"-generated", `(^|/)mock_[^/]*_test\.go$|\.gen\.ts$`,
}

func write(t *testing.T, dir, file string, n int) {
	t.Helper()
	p := filepath.Join(dir, file)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(strings.Repeat("x\n", n)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func commit(t *testing.T, dir, message string) {
	t.Helper()
	gittest.Run(t, dir, "add", "-A")
	gittest.Run(t, dir, "commit", "-q", "--allow-empty", "-m", message)
}

// branch is a repository whose main holds 10 lines in each of four files, on a branch that left it.
func branch(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gittest.Run(t, dir, "init", "-q", "-b", "main")
	for _, f := range []string{"cmd/a.go", "cmd/a_test.go", "internal/runner/r.go", "dashboard/src/b.tsx"} {
		write(t, dir, f, 10)
	}
	commit(t, dir, "start")
	gittest.Run(t, dir, "switch", "-q", "-c", "feature")
	return dir
}

// asked runs the command with spin's areas and args after them, against main.
func asked(t *testing.T, dir string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), append(append([]string{"-base", "main"}, spin...), args...), dir, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestABranchThatGrowsAnAreaIsRefusedWithTheTrailerItNeeds(t *testing.T) {
	dir := branch(t)
	write(t, dir, "cmd/a.go", 13)
	commit(t, dir, "cli: more")
	code, out, _ := asked(t, dir)
	if code != 1 || !strings.Contains(out, "Grows: cmd code 3 <why>") || !strings.Contains(out, "\n  cmd code +3\n") {
		t.Fatalf("exit %d, output:\n%s", code, out)
	}
	if !strings.Contains(out, "growth: 43 lines of .go .ts .tsx, +3 since main") {
		t.Errorf("the total and the growth are not said:\n%s", out)
	}
}

func TestAGrowthACommitAnswersForPasses(t *testing.T) {
	dir := branch(t)
	write(t, dir, "cmd/a.go", 13)
	commit(t, dir, "cli: more\n\nGrows: cmd code 3 the CLI gets logs\nCo-Authored-By: A <a@spin.invalid>")
	if code, out, errs := asked(t, dir); code != 0 {
		t.Fatalf("exit %d:\n%s%s", code, out, errs)
	}
	write(t, dir, "cmd/a.go", 15)
	commit(t, dir, "cli: and more")
	if code, out, _ := asked(t, dir); code != 1 || !strings.Contains(out, "Grows: cmd code 2 <why>") {
		t.Fatalf("exit %d, output:\n%s", code, out)
	}
	commit(t, dir, "why\n\nGrows: cmd code 2 it follows them too")
	if code, out, errs := asked(t, dir); code != 0 {
		t.Fatalf("two trailers for one area do not add up: exit %d:\n%s%s", code, out, errs)
	}
	write(t, dir, "versions.go", 4)
	commit(t, dir, "pins\n\nGrows: other code 4 the root package reads its pins")
	if code, out, errs := asked(t, dir); code != 0 {
		t.Fatalf("a file in no area is not answered for as other: exit %d:\n%s%s", code, out, errs)
	}
}

func TestATrailerWithNoReasonOrNoSuchAreaIsRefused(t *testing.T) {
	for _, said := range []string{"cmd code 3", "cmd code three why", "cmd 3 why", "cmd/cli code 3 why", "cmd code 99999999999999999999 why"} {
		t.Run(said, func(t *testing.T) {
			dir := branch(t)
			write(t, dir, "cmd/a.go", 13)
			commit(t, dir, "cli: more\n\nGrows: "+said)
			if code, _, errs := asked(t, dir); code != 2 || !strings.Contains(errs, `"Grows: `+said+`"`) {
				t.Fatalf("exit %d, want 2 naming the trailer; stderr:\n%s", code, errs)
			}
		})
	}
}

func TestWhatOneAreaDeletesDoesNotPayForAnother(t *testing.T) {
	dir := branch(t)
	write(t, dir, "cmd/a.go", 1)
	write(t, dir, "cmd/a_test.go", 11)
	commit(t, dir, "cli: tests for code")
	if code, out, _ := asked(t, dir); code != 1 || !strings.Contains(out, "Grows: cmd tests 1 <why>") || strings.Contains(out, "Grows: cmd code") {
		t.Fatalf("exit %d, output:\n%s", code, out)
	}
}

func TestAMoveInsideAnAreaAndAGeneratedFileAreNoGrowth(t *testing.T) {
	dir := branch(t)
	gittest.Run(t, dir, "mv", "cmd/a.go", "cmd/moved.go")
	write(t, dir, "cmd/mock_store_test.go", 500)
	write(t, dir, "dashboard/src/routeTree.gen.ts", 500)
	write(t, dir, "docs/a.md", 500)
	write(t, dir, "cmd/logo.png", 500)
	commit(t, dir, "cli: a file by its name")
	if code, out, errs := asked(t, dir); code != 0 || strings.Contains(out, "cmd code") {
		t.Fatalf("exit %d:\n%s%s", code, out, errs)
	}
}

func TestWhatMainGainedSinceIsNotTheBranchs(t *testing.T) {
	dir := branch(t)
	gittest.Run(t, dir, "switch", "-q", "main")
	write(t, dir, "cmd/a.go", 1)
	commit(t, dir, "main deletes")
	gittest.Run(t, dir, "switch", "-q", "feature")
	if code, out, errs := asked(t, dir); code != 0 || !strings.Contains(out, "growth: 40 lines of .go .ts .tsx, +0 since main") {
		t.Fatalf("exit %d:\n%s%s", code, out, errs)
	}
}

func TestAFileIsCountedInItsArea(t *testing.T) {
	spinTree, err := newTree(spin[1], spin[3], spin[5], spin[7])
	if err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{
		"internal/runner/vmm/a.go":       "internal/runner code",
		"internal/runnerx/a.go":          "internal code",
		"internal/e2e/a.go":              "internal tests",
		"dashboard/e2e/launch.spec.ts":   "dashboard tests",
		"dashboard/src/a.test.tsx":       "dashboard tests",
		"hack/growth/main.go":            "hack code",
		"hack/analyzers/x/testdata/a.go": "hack tests",
		"versions_test.go":               "other tests",
	} {
		if a, ok := spinTree.areaOf(file); !ok || a.String() != want {
			t.Errorf("%s is counted in %q, want %q", file, a, want)
		}
	}
	// The order -areas lists them in is not what decides: the longest directory does.
	reversed, err := newTree("internal, internal/runner", ".go", `_test\.go$`, "")
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := reversed.areaOf("internal/runner/a.go"); a.dir != "internal/runner" {
		t.Errorf("internal/runner/a.go is counted in %q", a)
	}
}

func TestTheDefaultsCountGoWithItsTestdataAsTests(t *testing.T) {
	dir := branch(t)
	write(t, dir, "boot/testdata/probe/main.go", 7)
	write(t, dir, "dashboard/src/b.tsx", 50)
	commit(t, dir, "boot: a probe")
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"-base", "main", "-areas", "boot,cmd"}, dir, &stdout, &stderr)
	if out := stdout.String(); code != 1 || !strings.Contains(out, "Grows: boot tests 7 <why>") || strings.Contains(out, "other") ||
		!strings.Contains(out, "growth: 37 lines of .go,") {
		t.Fatalf("exit %d, output:\n%s%s", code, out, stderr.String())
	}
}

func TestTheJobsSummaryIsAddedToAndStillSaysTheBranchGrew(t *testing.T) {
	dir := branch(t)
	write(t, dir, "cmd/a.go", 13)
	commit(t, dir, "cli: more")
	summary := filepath.Join(t.TempDir(), "summary")
	if err := os.WriteFile(summary, []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := asked(t, dir, "-summary", summary); code != 1 {
		t.Fatalf("exit %d, want the growth's:\n%s", code, out)
	}
	got, err := os.ReadFile(summary)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(got), "before\n```\ngrowth: 43 lines") {
		t.Errorf("the summary reads:\n%s", got)
	}
	if code, _, errs := asked(t, dir, "-summary", filepath.Join(dir, "nowhere", "summary")); code != 2 || !strings.Contains(errs, "nowhere") {
		t.Errorf("a summary that cannot be written: exit %d:\n%s", code, errs)
	}
}

func TestANumstatRecordIsReadOrRefused(t *testing.T) {
	cmd := tree{areas: []string{"cmd"}, exts: []string{".go"}, tests: regexp.MustCompile(`_test\.go$`)}
	got, err := cmd.netLines("3\t1\tcmd/a\tb.go\x00-\t-\tcmd/binary.go\x00")
	if err != nil || len(got) != 1 || got[area{"cmd", "code"}] != 2 {
		t.Errorf("got %v, %v", got, err)
	}
	for _, bad := range []string{"3\tcmd/a.go", "x\t1\tcmd/a.go", "1\tx\tcmd/a.go"} {
		if _, err := cmd.netLines(bad); err == nil {
			t.Errorf("%q was read as a record", bad)
		}
	}
}

func TestABaseGitDoesNotKnowIsSaidInGitsWords(t *testing.T) {
	dir := branch(t)
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"-base", "nowhere"}, dir, &stdout, &stderr); code != 2 ||
		!strings.Contains(stderr.String(), "git merge-base:") || !strings.Contains(stderr.String(), "nowhere") {
		t.Fatalf("exit %d, stderr:\n%s", code, stderr.String())
	}
}

func TestAnAreaOrAPatternThatCannotBeReadIsRefused(t *testing.T) {
	dir := branch(t)
	for _, args := range [][]string{
		{"-areas", "cmd,other"},
		{"-areas", "cmd/"},
		{"-areas", "/cmd"},
		{"-areas", "my cmd"},
		{"-tests", "("},
		{"-generated", "("},
		{"-no-such-flag"},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), append([]string{"-base", "main"}, args...), dir, &stdout, &stderr); code != 2 || stdout.Len() != 0 {
			t.Errorf("%v: exit %d, stdout:\n%s", args, code, stdout.String())
		}
	}
}
