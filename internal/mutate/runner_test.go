package mutate_test

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/spin-stack/go-tools/internal/gittest"
	"github.com/spin-stack/go-tools/internal/mutate"
)

// A cap is spread over the changed functions, one edit of each a round, so it covers as many of
// them as it can rather than the first one exhaustively; under the cap, every edit is taken.
// Shards keep a package whole, deal the largest first to the smallest share, and between them
// hold every edit once.
func TestShardsKeepAPackageWholeUnlessItHoldsMoreThanOneAndComeOutAboutEven(t *testing.T) {
	var all []mutate.Mutation
	// Not in the order of their names, so the order dealt is the counts'.
	for pkg, n := range map[string]int{"a": 2, "b": 5, "c": 3, "d": 2} {
		for i := range n {
			all = append(all, mutate.Mutation{File: pkg + "/x.go", Line: i + 1})
		}
	}
	packages := func(ms []mutate.Mutation) map[string]int {
		out := map[string]int{}
		for _, m := range ms {
			out[filepath.Dir(m.File)]++
		}
		return out
	}
	assert.Equal(t, map[string]int{"b": 5, "d": 2}, packages(mutate.Shard(all, 1, 2)))
	assert.Equal(t, map[string]int{"c": 3, "a": 2}, packages(mutate.Shard(all, 2, 2)))
	assert.Len(t, mutate.Shard(all, 1, 1), 12)
	assert.Equal(t, map[string]int{"b": 3}, packages(mutate.Shard(all, 4, 4)),
		"b holds more than a share of three, so it is dealt an edit at a time after the whole packages")

	var big []mutate.Mutation
	for i := range 40 {
		big = append(big, mutate.Mutation{File: "big/x.go", Line: i + 1})
	}
	for i := range 4 {
		big = append(big, mutate.Mutation{File: "small/x.go", Line: i + 1})
	}
	first, second := mutate.Shard(big, 1, 2), mutate.Shard(big, 2, 2)
	assert.Equal(t, map[string]int{"big": 20, "small": 4}, packages(first), "pieces of five, a quarter of a share of 22")
	assert.Equal(t, map[string]int{"big": 20}, packages(second))
	assert.Equal(t, 1, first[0].Line, "a piece is edits in the order planned")
	assert.Equal(t, 6, second[0].Line)

	of := func(sizes map[string]int) []mutate.Mutation {
		var out []mutate.Mutation
		for _, pkg := range slices.Sorted(maps.Keys(sizes)) {
			for i := range sizes[pkg] {
				out = append(out, mutate.Mutation{File: pkg + "/x.go", Line: i + 1})
			}
		}
		return out
	}
	assert.Equal(t, map[string]int{"x": 3}, packages(mutate.Shard(of(map[string]int{"x": 3, "y": 2}), 1, 2)),
		"a share of five edits in two is three, which x does not exceed")
	assert.Equal(t, map[string]int{"y": 5, "x": 1}, packages(mutate.Shard(of(map[string]int{"x": 7, "y": 5}), 1, 2)),
		"a share of twelve in two is six, which x exceeds")
}

func TestACapIsSpreadOverTheChangedFunctions(t *testing.T) {
	m := func(file, fn, what string) mutate.Mutation { return mutate.Mutation{File: file, Func: fn, What: what} }
	all := []mutate.Mutation{
		m("a.go", "F", "1"), m("a.go", "F", "2"), m("a.go", "F", "3"),
		m("a.go", "G", "1"),
		m("b.go", "F", "1"), m("b.go", "F", "2"),
	}
	key := func(ms []mutate.Mutation) []string {
		var out []string
		for _, m := range ms {
			out = append(out, m.File+":"+m.Func+":"+m.What)
		}
		return out
	}
	assert.Equal(t, []string{"a.go:F:1", "a.go:G:1", "b.go:F:1", "a.go:F:2"}, key(mutate.Spread(all, 4)),
		"a function of the same name in another file is another function, and each is taken once a round")
	assert.Equal(t, []string{"a.go:F:1", "a.go:G:1", "b.go:F:1", "a.go:F:2", "b.go:F:2", "a.go:F:3"}, key(mutate.Spread(all, 10)))
	assert.Equal(t, []string{"a.go:F:1"}, key(mutate.Spread(all, 1)))
	assert.Empty(t, mutate.Spread(all, 0))
	assert.Empty(t, mutate.Spread(nil, 3))
}

// Every edit is put to the tests and counted once, as the tests answered it, and each is said as
// it comes: Double's refused by TestDouble, Half's and Sign's let through by tests that check neither, and
// a package with no tests named rather than counted as a survivor.
func TestEveryEditIsCountedAsTheTestsAnswered(t *testing.T) {
	dir := refuses(t)
	plan, err := mutate.Plan(filepath.Join(dir, "code.go"), map[int]bool{4: true, 8: true, 13: true, 14: true})
	require.NoError(t, err)

	bare := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bare, "go.mod"), []byte("module example.com/bare\n\ngo 1.24\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(bare, "code.go"), []byte("package bare\n\nfunc Double(n int) int {\n\treturn n + n\n}\n\nfunc Wide() int64 {\n\treturn 5\n}\n"), 0o600))
	untested, err := mutate.Plan(filepath.Join(bare, "code.go"), map[int]bool{4: true, 8: true})
	require.NoError(t, err)
	require.NotEmpty(t, untested)

	chosen := slices.Concat(plan, untested)
	for i := range chosen {
		chosen[i].ID = i + 1
	}
	var said strings.Builder
	tally, err := mutate.RunAll(t.Context(), chosen, nil, "2m", 2, nil, &said)
	require.NoError(t, err)

	var double, unchecked int
	for _, m := range plan {
		if m.Func == "Double" {
			double++
		} else {
			unchecked++
		}
	}
	require.Positive(t, double)
	require.GreaterOrEqual(t, unchecked, 2, "the order of the survivors needs two of them")
	assert.Equal(t, double, tally.Killed, "Double's edits refused: %s", said.String())
	assert.Len(t, tally.Survived, unchecked, "Half's and Sign's edits let through: %s", said.String())
	for _, m := range tally.Survived {
		assert.NotEqual(t, "Double", m.Func)
	}
	assert.True(t, slices.IsSortedFunc(tally.Survived, func(a, b mutate.Mutation) int { return strings.Compare(a.String(), b.String()) }),
		"the survivors are not in order: %v", tally.Survived)
	assert.Equal(t, len(untested), tally.Untested)
	assert.Equal(t, map[string]bool{bare: true}, tally.UntestedPackages)
	assert.Zero(t, tally.Unbuildable)
	assert.Equal(t, double, strings.Count(said.String(), "  refused   "))
	assert.Equal(t, unchecked, strings.Count(said.String(), "  SURVIVED  "))
	assert.Contains(t, said.String(), fmt.Sprintf("%s: %d edit(s) in one binary, 0 built alone", dir, len(plan)),
		"the package's edits were not built into its schema")
	assert.Contains(t, said.String(), bare+": 2 edit(s) in one binary, 1 built alone",
		"Wide's int64 literal is built alone, and a run of one is what is timed")
	assert.NotContains(t, said.String(), " took ", "a run under a minute was said to be slow")
	assert.NotContains(t, said.String(), "in their copy of the module", "tests that wrote nothing were said to have")
}

// A test that fails with nothing broken refuses no edit: the coverage the run measures first says
// so, for an edit in the package's binary and for one built alone. Asked anyway, it would refuse
// every edit, and a change would pass the gate on a broken test. And the run fails naming it, once
// every edit was asked: passing, it is a green check over a test that fails.
func TestATestThatAlwaysFailsRefusesNothing(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":       "module example.com/broken\n\ngo 1.24\n",
		"code.go":      "package broken\n\nfunc One() int {\n\treturn 1\n}\n\nfunc Wide() int64 {\n\treturn 5\n}\n",
		"code_test.go": "package broken\n\nimport \"testing\"\n\nfunc TestBroken(t *testing.T) {\n\t_, _ = One(), Wide()\n\tt.Fatal(\"broken regardless\")\n}\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	plan, err := mutate.Plan(filepath.Join(dir, "code.go"), map[int]bool{4: true, 8: true})
	require.NoError(t, err)
	for i := range plan {
		plan[i].ID = i + 1
	}
	var said strings.Builder
	tally, err := mutate.RunAll(t.Context(), plan, nil, "2m", 2, nil, &said)
	require.Error(t, err, "a run with a test that fails with nothing broken passed")
	assert.Contains(t, err.Error(), dir+": TestBroken")
	assert.Equal(t, []string{dir + ": TestBroken"}, tally.Broken)
	assert.Contains(t, said.String(), dir+": 1 edit(s) in one binary, 1 built alone", "One's literal in the binary, Wide's alone")
	assert.Zero(t, tally.Killed, "a test broken regardless refused an edit: %s", said.String())
	assert.Len(t, tally.Survived, 2, "every edit is still asked, and said: %s", said.String())
}

// An importer's test that fails with nothing broken would refuse every edit asked of it, and the
// run would report none survived: an always-failing test in spin-stack/machine#418 gave
// "0 survived" on every run, all of them invalid. The first edit that reaches an importer
// checks its original tests and the run names any test already failing.
func TestAnImporterTestThatAlwaysFailsRefusesNothing(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":          "module example.com/importerbroken\n\ngo 1.24\n",
		"lib/lib.go":      "package lib\n\nfunc Double(n int) int {\n\treturn n + n\n}\n\nfunc Wide() int64 {\n\treturn 5\n}\n",
		"lib/lib_test.go": "package lib\n\nimport \"testing\"\n\nfunc TestRuns(t *testing.T) {\n\t_ = Double(2)\n}\n",
		"use/use.go":      "package use\n\nimport \"example.com/importerbroken/lib\"\n\nfunc Four() int { return lib.Double(2) }\n",
		"use/use_test.go": "package use\n\nimport \"testing\"\n\nfunc TestFour(t *testing.T) {\n\t_ = Four()\n}\n\n" +
			"func TestBroken(t *testing.T) {\n\tt.Fatal(\"broken regardless\")\n}\n",
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	t.Chdir(dir)
	plan, err := mutate.Plan(filepath.Join("lib", "lib.go"), map[int]bool{4: true, 8: true})
	require.NoError(t, err)
	require.NotEmpty(t, plan)
	for i := range plan {
		plan[i].ID = i + 1
	}
	var said strings.Builder
	tally, err := mutate.RunAll(t.Context(), plan, map[string][]string{"lib": {"./use"}}, "2m", 2, nil, &said)
	require.Error(t, err, "a run reached an importer with a broken baseline: %s", said.String())
	assert.Contains(t, err.Error(), "./use: TestBroken")
	assert.Equal(t, []string{"./use: TestBroken"}, tally.Broken)
	assert.Zero(t, tally.Killed, "an edit was asked, and refused by a test broken regardless: %s", said.String())
	assert.Empty(t, tally.Survived, "neither the schema nor the standalone edit has a verdict")
	assert.NotContains(t, said.String(), "refused")

	// The same edits never reach the broken importer when their own tests refuse them.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lib", "lib_test.go"), []byte(`package lib
import "testing"
func TestValues(t *testing.T) {
	if Double(2) != 4 || Wide() != 5 {
		t.Fatal("a value changed")
	}
}
`), 0o600))
	for _, jobs := range []int{1, 2} {
		tally, err := mutate.RunAll(t.Context(), plan, map[string][]string{"lib": {"./use"}}, "2m", jobs, nil, &said)
		require.NoError(t, err)
		assert.Empty(t, tally.Broken)
		assert.Len(t, tally.Refused, len(plan))
	}
}

// A package with no tests of its own is asked through the packages that import it, each built
// once: Double's edits are refused by the importer's test and Half's, which it never calls, are not.
func TestAPackageWithNoTestsIsAskedThroughItsImporters(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":          "module example.com/imp\n\ngo 1.24\n",
		"lib/lib.go":      "package lib\n\nfunc Double(n int) int {\n\treturn n + n\n}\n\nfunc Half(n int) int {\n\treturn n / 2\n}\n",
		"use/use.go":      "package use\n\nimport \"example.com/imp/lib\"\n\nfunc Four() int { return lib.Double(2) }\n",
		"use/use_test.go": "package use\n\nimport \"testing\"\n\nfunc TestFour(t *testing.T) {\n\tif Four() != 4 {\n\t\tt.Fatal(\"not four\")\n\t}\n}\n",
		"also/also.go":    "package also\n\nimport \"example.com/imp/lib\"\n\nvar _ = lib.Half\n",
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	t.Chdir(dir)
	plan, err := mutate.Plan(filepath.Join("lib", "lib.go"), map[int]bool{4: true, 8: true})
	require.NoError(t, err)
	var double, half int
	for i := range plan {
		plan[i].ID = i + 1
		if plan[i].Func == "Double" {
			double++
		} else {
			half++
		}
	}
	require.Positive(t, double)
	require.Positive(t, half)

	var said strings.Builder
	counted := func(what string) int {
		for _, cost := range mutate.Costs() {
			if cost.What == what {
				return cost.N
			}
		}
		return 0
	}
	runs, builds := counted("schema: run an importer's tests, unbroken"), counted("alone: build an importer's tests, unbroken")
	tally, err := mutate.RunAll(t.Context(), plan, map[string][]string{"lib": {"./use", "./also"}}, "2m", 2, nil, &said)
	require.NoError(t, err)
	assert.Equal(t, 1, counted("schema: run an importer's tests, unbroken")-runs, "every edit shares the same importer baseline")
	assert.Equal(t, builds, counted("alone: build an importer's tests, unbroken"), "the baseline ran the schema's binary, and built none of its own")
	assert.Equal(t, double, tally.Killed, "Double's edits refused by the importer: %s", said.String())
	assert.Len(t, tally.Survived, half, "Half's edits, which no importer's test reaches: %s", said.String())
	assert.Zero(t, tally.Untested, "a package whose importers have tests was said untested")
}

// An edit the run cannot even build a way to ask is an error, not an outcome: a file that is not
// there has no overlay.
func TestAnEditThatCannotBeAskedIsAnError(t *testing.T) {
	gone := mutate.Mutation{ID: 1, File: filepath.Join(t.TempDir(), "gone.go"), Func: "F", What: "+ becomes -"}
	_, err := mutate.RunAll(t.Context(), []mutate.Mutation{gone}, nil, "1m", 1, nil, &strings.Builder{})
	assert.Error(t, err)
}

// A test that writes into its directory writes into a copy of the module of its own, put back
// after every run, and never into the source. Run in the package's directory, the note the
// unmutated test leaves behind - while its coverage is measured - was there when each edit that
// stops Save writing it was asked, so every one of them was let through; with edits asked side by
// side, what one wrote was read by another's tests, a different set let through each run. And the
// note stayed in the checkout. The copy is the whole module, so the test still reads testdata/
// and ../doc.txt as it would in place.
func TestATestThatWritesInItsDirectoryWritesInACopyOfItsOwn(t *testing.T) {
	dir := notes(t)
	pkg := filepath.Join(dir, "p")
	plan, err := mutate.Plan(filepath.Join(pkg, "code.go"), map[int]bool{7: true})
	require.NoError(t, err)
	require.Len(t, plan, 2, "Save's comparison and its bound: %v", plan)
	for i := range plan {
		plan[i].ID = i + 1
	}
	var said strings.Builder
	tally, err := mutate.RunAll(t.Context(), plan, nil, "2m", 2, nil, &said)
	require.NoError(t, err)
	assert.Equal(t, len(plan), tally.Killed, "an edit that stops Save writing the note was let through: %s", said.String())
	assert.Empty(t, tally.Survived, said.String())
	assert.NoFileExists(t, filepath.Join(pkg, "note"), "a test's file was written into the source")
	assert.Equal(t, []string{filepath.Join(pkg, "note")}, tally.Wrote, "what the tests left is not said")
	assert.Contains(t, said.String(), "in their copy of the module, and not in the source: "+filepath.Join(pkg, "note")+"\n",
		"the report does not say what the tests left")
}

// The same of an edit built alone: its package's tests are built where the sources are, and run
// in the copy. Asked after a run that left the note, it is refused, and the note is in no source.
func TestAnEditBuiltAloneIsAskedInACopyOfItsOwn(t *testing.T) {
	dir := notes(t)
	code := filepath.Join(dir, "p", "code.go")
	tree := mutate.NewTree(t.TempDir())
	answer, err := mutate.Run(t.Context(), mutate.Mutation{File: code}, mutate.Asked{Timeout: "2m", Tree: tree})
	require.NoError(t, err)
	require.Equal(t, mutate.Survived, answer.Outcome, "the package's test fails unmutated: %s", answer.Said)
	assert.Contains(t, answer.Said, "ok  \texample.com/notes/p\n", "the package's answer is not named")

	plan, err := mutate.Plan(code, map[int]bool{7: true})
	require.NoError(t, err)
	require.NotEmpty(t, plan)
	overlay, err := mutate.Overlay(plan[0], t.TempDir())
	require.NoError(t, err)
	answer, err = mutate.Run(t.Context(), plan[0], mutate.Asked{Overlay: overlay, Timeout: "2m", Tree: tree})
	require.NoError(t, err)
	assert.Equal(t, mutate.Killed, answer.Outcome, "%s was let through by the note a run before it left: %s", plan[0], answer.Said)
	assert.Contains(t, answer.Said, "no note was written", "what refused it was not the package's own test")
	assert.Contains(t, answer.Said, "FAIL\texample.com/notes/p\n", "the package's refusal is not named")
	assert.NoFileExists(t, filepath.Join(dir, "p", "note"), "a test's file was written into the source")
	assert.Equal(t, []string{filepath.Join(dir, "p", "note")}, tree.Wrote())
}

// notes is a module whose package p has Save, which writes a note into the directory it runs in,
// and a test that reads what is around it and leaves the note behind, as many tests do.
func notes(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":            "module example.com/notes\n\ngo 1.24\n",
		"doc.txt":           "read from the package as ../doc.txt\n",
		"p/testdata/in.txt": "read from the package as testdata/in.txt\n",
		"p/code.go": "package p\n\nimport \"os\"\n\n// Save writes the note when there is something to put in it.\nfunc Save(n int) error {\n" +
			"\tif n > 0 {\n\t\treturn os.WriteFile(\"note\", []byte(\"noted\"), 0o600)\n\t}\n\treturn nil\n}\n",
		"p/code_test.go": "package p\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestSaveWritesTheNote(t *testing.T) {\n" +
			"\tfor _, path := range []string{\"testdata/in.txt\", \"../doc.txt\"} {\n\t\tif _, err := os.Stat(path); err != nil {\n\t\t\tt.Fatal(err)\n\t\t}\n\t}\n" +
			"\tif err := Save(1); err != nil {\n\t\tt.Fatal(err)\n\t}\n" +
			"\tif _, err := os.Stat(\"note\"); err != nil {\n\t\tt.Fatal(\"no note was written\")\n\t}\n}\n",
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}
	return dir
}

// An edit the package's own tests let through is asked of its importers, side by side, until one
// refuses it: lib's test calls Double and checks nothing, also's the same, and use's holds it. In
// the package's binary and its importers', and built alone.
func TestAnEditItsOwnTestsLetThroughIsAskedOfItsImporters(t *testing.T) {
	layered(t)
	importers := []string{"./also", "./use"}
	plan, err := mutate.Plan(filepath.Join("lib", "lib.go"), map[int]bool{4: true})
	require.NoError(t, err)
	require.NotEmpty(t, plan)
	for i := range plan {
		plan[i].ID = i + 1
	}
	var said strings.Builder
	tally, err := mutate.RunAll(t.Context(), plan, map[string][]string{"lib": importers}, "2m", 2, nil, &said)
	require.NoError(t, err)
	assert.Equal(t, len(plan), tally.Killed, "Double's edits are refused by use, after lib and also let them through: %s", said.String())

	overlay, err := mutate.Overlay(plan[0], t.TempDir())
	require.NoError(t, err)
	outcome, out := runTests(t, plan[0], mutate.Asked{Overlay: overlay, Timeout: "2m", Importers: importers})
	assert.Equal(t, mutate.Killed, outcome, "built alone, %s was not refused by use: %s", plan[0], out)
	// Each package that answered is named as go test names it, with what it said; also may not
	// have, once use refused the edit.
	for _, verdict := range []string{"ok  \texample.com/layered/lib\n", "FAIL\texample.com/layered/use\n"} {
		assert.Contains(t, out, verdict, "the packages asked are not each named with their answer")
	}
}

// layered is a module, and the directory this runs from, whose lib's Double is called by the tests
// of lib and of its importer also, which check nothing, and held by those of its importer use.
func layered(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	runs := "\n\nimport (\n\t\"testing\"\n\n\t\"example.com/layered/lib\"\n)\n\nfunc TestRuns(t *testing.T) {\n\t_ = lib.Double(2)\n}\n"
	for name, body := range map[string]string{
		"go.mod":            "module example.com/layered\n\ngo 1.24\n",
		"lib/lib.go":        "package lib\n\nfunc Double(n int) int {\n\treturn n + n\n}\n",
		"lib/lib_test.go":   "package lib_test" + runs,
		"also/also.go":      "package also\n",
		"also/also_test.go": "package also_test" + runs,
		"use/use.go":        "package use\n\nimport \"example.com/layered/lib\"\n\nfunc Four() int { return lib.Double(2) }\n",
		"use/use_test.go":   "package use\n\nimport \"testing\"\n\nfunc TestFour(t *testing.T) {\n\tif Four() != 4 {\n\t\tt.Fatal(\"not four\")\n\t}\n}\n",
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	t.Chdir(dir)
}

// An importer's test that fails with nothing to do with the edit refuses nothing: one that fails
// every other run, or every run after its first, as a test does under load or once something it
// shares has moved. Its importer's baseline was its first run, and passed, so an edit nothing
// observes - n of one, which is as ready as two - was refused by the failure that came next
// (spin-stack/go-tools#237). Asked again with the edit in and without it, the test is said to be
// flaky, and the edit refused by none: in the package's binary, of a test that fails every other
// run, and built alone, of one that fails every run after its first.
func TestAnImporterTestThatFailsWithoutTheEditRefusesNothing(t *testing.T) {
	for _, c := range []struct {
		name, built string
		line        int
		fails, said string
	}{
		{"in the package's binary", "1 edit(s) in one binary, 0 built alone", 5, "runs%2 == 0", "passed when asked again"},
		{"built alone", "0 edit(s) in one binary, 1 built alone", 11, "runs > 1", "fails without the edit too"},
	} {
		t.Run(c.name, func(t *testing.T) {
			flaky(t, c.fails)
			m := editOf(t, filepath.Join("lib", "lib.go"), c.line, "1 becomes 2")
			m.ID = 1
			var said strings.Builder
			tally, err := mutate.RunAll(t.Context(), []mutate.Mutation{m}, map[string][]string{"lib": {"./caller"}}, "2m", 1, nil, &said)
			require.NoError(t, err, "%s", said.String())
			require.Contains(t, said.String(), "  lib: "+c.built+"\n")
			assert.Zero(t, tally.Killed, "an edit nothing observes was refused by a test that fails without it: %s", said.String())
			assert.Empty(t, tally.Refused)
			assert.Contains(t, said.String(), "  FLAKY     "+m.String()+" (./caller: TestLoaded "+c.said+")\n",
				"the test that failed is not named as flaky")
		})
	}
}

// A test that fails with the edit in, again, and passes without it refuses the edit, and the
// report names it, not the failure of another binary's it printed first: caller's TestReady holds
// what Ready and Wide answer, beside a TestLoaded that fails every other run. In the package's
// binary and built alone.
func TestAnImporterTestThatRefusesAnEditIsNamed(t *testing.T) {
	flaky(t, "runs%2 == 0")
	file := filepath.Join("lib", "lib.go")
	edits := []mutate.Mutation{editOf(t, file, 6, "> becomes <="), editOf(t, file, 12, "0 becomes 1")}
	for i := range edits {
		edits[i].ID = i + 1
	}
	var said strings.Builder
	tally, err := mutate.RunAll(t.Context(), edits, map[string][]string{"lib": {"./caller"}}, "2m", 1, nil, &said)
	require.NoError(t, err, "%s", said.String())
	require.Contains(t, said.String(), "  lib: 1 edit(s) in one binary, 1 built alone\n")
	assert.Equal(t, 2, tally.Killed, "%s", said.String())
	for _, m := range edits {
		assert.Contains(t, said.String(), "  refused   "+m.String()+" (by ./caller: TestReady)\n",
			"the refusal does not name the test that refused it")
	}
}

// flaky is a module, and the directory this runs from, whose lib's Ready and Wide - Ready of an
// int64, whose literal no schema builds an edit of - are called by lib's own test, which checks
// nothing, and held by its importer caller's TestReady, which first prints a failure of another
// binary's, as a test that runs one does. caller's TestLoaded reads nothing of lib, and fails on
// the runs fails names, counted across every process that runs it.
func flaky(t *testing.T, fails string) {
	t.Helper()
	dir := t.TempDir()
	runs := strconv.Quote(filepath.Join(t.TempDir(), "runs"))
	for name, body := range map[string]string{
		"go.mod": "module example.com/flaky\n\ngo 1.24\n",
		"lib/lib.go": "package lib\n\n// Ready is whether there is one.\nfunc Ready() bool {\n\tn := 1\n\treturn n > 0\n}\n\n" +
			"// Wide is Ready, of an int64.\nfunc Wide() bool {\n\tvar n int64 = 1\n\treturn n > 0\n}\n",
		"lib/lib_test.go": "package lib\n\nimport \"testing\"\n\nfunc TestRuns(t *testing.T) {\n\t_, _ = Ready(), Wide()\n}\n",
		"caller/caller.go": "package caller\n\nimport \"example.com/flaky/lib\"\n\n// Ready is whether lib is, both ways.\n" +
			"func Ready() bool { return lib.Ready() && lib.Wide() }\n",
		"caller/caller_test.go": "package caller\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\n" +
			"func TestReady(t *testing.T) {\n\t_, _ = os.Stdout.WriteString(\"--- FAIL: TestInner (0.00s)\\n\")\n\tif !Ready() {\n\t\tt.Fatal(\"not ready\")\n\t}\n}\n\n" +
			"func TestLoaded(t *testing.T) {\n\tf, err := os.OpenFile(" + runs + ", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)\n" +
			"\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n\t_, _ = f.WriteString(\".\")\n\t_ = f.Close()\n" +
			"\tinfo, err := os.Stat(" + runs + ")\n\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n" +
			"\tif runs := info.Size(); " + fails + " {\n\t\tt.Fatalf(\"run %d fails, whatever the code\", runs)\n\t}\n}\n",
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	t.Chdir(dir)
}

// editOf is the edit Plan makes on line of file that does what.
func editOf(t *testing.T, file string, line int, what string) mutate.Mutation {
	t.Helper()
	plan, err := mutate.Plan(file, nil)
	require.NoError(t, err)
	for _, m := range plan {
		if m.Line == line && m.What == what {
			return m
		}
	}
	t.Fatalf("no edit on line %d does %q: %v", line, what, whats(plan))
	return mutate.Mutation{}
}

// Each test process has a temporary directory of its own, emptied after it: the same tests run
// in many processes at once here, which go test never does, and a path a test or the code makes
// under os.TempDir() - a cache folder named by the millisecond - was one they all shared, so a
// test failed beside another with nothing broken, was asked about no edit, and the edits only it
// reached were let through. Here each test claims a file there and leaves it: shared, Half's edit,
// which nothing checks, is refused by a claim another run made, not let through.
func TestEachTestProcessHasATemporaryDirectoryOfItsOwn(t *testing.T) {
	outer := t.TempDir()
	t.Setenv("TMPDIR", outer)
	dir := t.TempDir()
	claim := "\tf, err := os.OpenFile(filepath.Join(os.TempDir(), \"claimed-\"+t.Name()), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)\n" +
		"\tif err != nil {\n\t\tt.Fatal(\"the temporary directory is shared: \", err)\n\t}\n\t_ = f.Close()\n"
	for name, body := range map[string]string{
		"go.mod":  "module example.com/claims\n\ngo 1.24\n",
		"code.go": "package claims\n\nfunc Double(n int) int {\n\treturn n + n\n}\n\nfunc Half(n int) int {\n\treturn n / 2\n}\n",
		"code_test.go": "package claims\n\nimport (\n\t\"os\"\n\t\"path/filepath\"\n\t\"testing\"\n)\n\n" +
			"func TestDouble(t *testing.T) {\n" + claim + "\tif Double(2) != 4 {\n\t\tt.Fatal(\"not doubled\")\n\t}\n}\n\n" +
			"func TestHalf(t *testing.T) {\n" + claim + "\t_ = Half(4)\n}\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	plan, err := mutate.Plan(filepath.Join(dir, "code.go"), map[int]bool{4: true, 8: true})
	require.NoError(t, err)
	var double, half int
	for i := range plan {
		plan[i].ID = i + 1
		if plan[i].Func == "Double" {
			double++
		} else {
			half++
		}
	}
	require.Positive(t, double)
	require.Positive(t, half)
	var said strings.Builder
	tally, err := mutate.RunAll(t.Context(), plan, nil, "2m", 2, nil, &said)
	require.NoError(t, err)
	assert.Equal(t, double, tally.Killed, "only Double's edits are refused: %s", said.String())
	assert.Len(t, tally.Survived, half, "Half's edits, which nothing checks, were refused by a claim another run made: %s", said.String())
	left, err := os.ReadDir(outer)
	require.NoError(t, err)
	for _, e := range left {
		assert.NotContains(t, e.Name(), "claimed-", "a test's temporary file was left in the temporary directory mutate was given")
	}
}

// A directory git ignores is not in the copy, as it is not in a clean checkout: a developer's
// _output, where a build put its binaries, was linked into every copy, so tests run side by side
// in different copies wrote into one directory, collided, and failed. Each failure refused an edit
// that CI, whose checkout had no _output, let through (spin-stack/machine#418). Here each test
// claims a file in ../_output and leaves it: shared, Half's edit, which nothing checks, is refused
// by a claim another run made. The checkout's _output keeps only what it held.
func TestADirectoryGitIgnoresIsNotSharedWithTheCopies(t *testing.T) {
	dir := t.TempDir()
	claim := "\tif err := os.MkdirAll(\"_output\", 0o700); err != nil {\n\t\tt.Fatal(err)\n\t}\n" +
		"\tf, err := os.OpenFile(filepath.Join(\"_output\", \"claimed-\"+t.Name()), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)\n" +
		"\tif err != nil {\n\t\tt.Fatal(\"_output is shared: \", err)\n\t}\n\t_ = f.Close()\n"
	for name, body := range map[string]string{
		"go.mod":             "module example.com/ignored\n\ngo 1.24\n",
		".gitignore":         "_output/\n",
		"_output/bin/a-tool": "built by the checkout's own build\n",
		"code.go":            "package ignored\n\nfunc Double(n int) int {\n\treturn n + n\n}\n\nfunc Half(n int) int {\n\treturn n / 2\n}\n",
		"code_test.go": "package ignored\n\nimport (\n\t\"os\"\n\t\"path/filepath\"\n\t\"testing\"\n)\n\n" +
			"func TestDouble(t *testing.T) {\n" + claim + "\tif Double(2) != 4 {\n\t\tt.Fatal(\"not doubled\")\n\t}\n}\n\n" +
			"func TestHalf(t *testing.T) {\n" + claim + "\t_ = Half(4)\n}\n",
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}
	gittest.Run(t, dir, "init", "-q")
	gittest.Run(t, dir, "add", ".")
	plan, err := mutate.Plan(filepath.Join(dir, "code.go"), map[int]bool{4: true, 8: true})
	require.NoError(t, err)
	var double, half int
	for i := range plan {
		plan[i].ID = i + 1
		if plan[i].Func == "Double" {
			double++
		} else {
			half++
		}
	}
	require.Positive(t, double)
	require.Positive(t, half)
	var said strings.Builder
	tally, err := mutate.RunAll(t.Context(), plan, nil, "2m", 2, nil, &said)
	require.NoError(t, err)
	assert.Equal(t, double, tally.Killed, "only Double's edits are refused: %s", said.String())
	assert.Len(t, tally.Survived, half, "Half's edits, which nothing checks, were refused by a claim another copy made: %s", said.String())
	left, err := os.ReadDir(filepath.Join(dir, "_output"))
	require.NoError(t, err)
	var names []string
	for _, e := range left {
		names = append(names, e.Name())
	}
	assert.Equal(t, []string{"bin"}, names, "a test wrote into the checkout's _output")
}

// A run cancelled while a test binary is asked about an edit stops it, asks nothing more, and
// fails, leaving no directory of its own behind. The killed binary failed, and counted, the edit
// it was asked about would read as refused: a Ctrl+C that made a gate pass.
func TestACancelledRunStopsItsTestsAndCountsNothing(t *testing.T) {
	dir := t.TempDir()
	asked := filepath.Join(t.TempDir(), "asked")
	for name, body := range map[string]string{
		"go.mod":  "module example.com/hangs\n\ngo 1.24\n",
		"code.go": "package hangs\n\nfunc Double(n int) int {\n\treturn n + n\n}\n",
		"code_test.go": "package hangs\n\nimport (\n\t\"os\"\n\t\"testing\"\n\t\"time\"\n)\n\n" +
			"func TestDouble(t *testing.T) {\n\tif Double(2) != 4 {\n\t\t_ = os.WriteFile(" + strconv.Quote(asked) + ", nil, 0o600)\n" +
			"\t\ttime.Sleep(time.Hour)\n\t}\n}\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	plan, err := mutate.Plan(filepath.Join(dir, "code.go"), map[int]bool{4: true})
	require.NoError(t, err)
	require.NotEmpty(t, plan)
	for i := range plan {
		plan[i].ID = i + 1
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for {
			if _, err := os.Stat(asked); err == nil {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	var said strings.Builder
	started := time.Now()
	tally, err := mutate.RunAll(ctx, plan, nil, "2m", 1, nil, &said)
	require.ErrorIs(t, err, context.Canceled, "said: %s", said.String())
	assert.Less(t, time.Since(started), 30*time.Second, "the test binary asked about the edit was not stopped")
	assert.Zero(t, tally.Killed, "an edit was counted as refused: %s", said.String())
	assert.Empty(t, tally.Refused)
	assert.Empty(t, tally.Survived)
	assert.NotContains(t, said.String(), "refused ")
	assert.NotContains(t, said.String(), "SURVIVED")
	left, err := os.ReadDir(tmp)
	require.NoError(t, err)
	assert.Empty(t, left, "the run left these in TMPDIR")
}
