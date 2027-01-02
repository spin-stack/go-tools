package mutate_test

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/spin-stack/go-tools/internal/mutate"
)

// hintedModule is a module of a package with tests of its own and one that imports it, and the
// edits of lib: Double's, which the schema builds and TestDouble refuses; Wide's, which is built
// alone and TestWide refuses; and Twice's, which only the importer's TestFour reaches.
func hintedModule(t *testing.T) (dir string, plan func() []mutate.Mutation) {
	t.Helper()
	dir = t.TempDir()
	for name, body := range map[string]string{
		"go.mod": "module example.com/hinted\n\ngo 1.24\n",
		"lib/lib.go": "package lib\n\nfunc Double(n int) int {\n\treturn n + n\n}\n\nfunc Wide() int64 {\n\treturn 5\n}\n\n" +
			"func Twice(n int) int {\n\treturn n + n\n}\n",
		"lib/lib_test.go": "package lib\n\nimport \"testing\"\n\nfunc TestDouble(t *testing.T) {\n\tif Double(2) != 4 {\n\t\tt.Fatal(\"not four\")\n\t}\n}\n\n" +
			"func TestWide(t *testing.T) {\n\tif Wide() != 5 {\n\t\tt.Fatal(\"not five\")\n\t}\n}\n\nfunc TestRuns(t *testing.T) {\n\t_ = Double(2)\n}\n",
		"use/use.go":      "package use\n\nimport \"example.com/hinted/lib\"\n\nfunc Four() int { return lib.Twice(2) }\n",
		"use/use_test.go": "package use\n\nimport \"testing\"\n\nfunc TestFour(t *testing.T) {\n\tif Four() != 4 {\n\t\tt.Fatal(\"not four\")\n\t}\n}\n",
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	t.Chdir(dir)
	return dir, func() []mutate.Mutation {
		t.Helper()
		planned, err := mutate.Plan(filepath.Join("lib", "lib.go"), nil)
		require.NoError(t, err)
		require.Len(t, planned, 5, "two of each addition, and the literal")
		for i := range planned {
			planned[i].ID = i + 1
		}
		return planned
	}
}

// ran is how many processes a run has started for what, so far.
func ran(what string) int {
	for _, cost := range mutate.Costs() {
		if cost.What == what {
			return cost.N
		}
	}
	return 0
}

// hintFiles is every hint under store, by its path.
func hintFiles(t *testing.T, store string) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	root := filepath.Join(store, "hints")
	under := os.DirFS(root)
	require.NoError(t, fs.WalkDir(under, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := fs.ReadFile(under, path)
		if err != nil {
			return err
		}
		var hint map[string]any
		require.NoError(t, json.Unmarshal(raw, &hint), "%s", raw)
		out[filepath.Join(root, path)] = hint
		return nil
	}))
	return out
}

// A second push moves the code and changes the tests beside it, and every edit is where it was:
// each is asked of the test that refused it before, alone, with the edit and without, and refused
// on that. The package is then not measured and the importer never runs unbroken, and the run
// says which package it did not look for a failing test in.
func TestAnEditIsAskedFirstOfTheTestThatRefusedItBefore(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the tests of a module of its own, once for each edit")
	}
	dir, plan := hintedModule(t)
	store := t.TempDir()
	importers := map[string][]string{"lib": {"./use"}}

	var said strings.Builder
	first := mutate.OpenHints(store)
	tally, err := mutate.RunAll(t.Context(), plan(), importers, "2m", 2, first, &said)
	require.NoError(t, err, "%s", said.String())
	require.Len(t, tally.Refused, 5, "%s", said.String())
	assert.Zero(t, tally.Hinted, "a run with nothing kept was hinted")
	assert.Empty(t, tally.Unmeasured)
	assert.Equal(t, mutate.HintStats{Kept: 5}, first.Stats())
	by := map[string]string{}
	for _, hint := range hintFiles(t, store) {
		assert.InDelta(t, 1, hint["version"], 0)
		key, _ := hint["key"].(map[string]any)
		assert.Equal(t, "lib", key["package"])
		assert.Equal(t, "lib/lib.go", key["file"])
		by[fmt.Sprint(key["func"])] = fmt.Sprint(hint["by_package"], " ", hint["by_test"])
		assert.Positive(t, hint["alone_ns"], "%s was kept without the time it took alone, its own package's or an importer's", hint["by_test"])
	}
	assert.Equal(t, map[string]string{"Double": "./lib TestDouble", "Wide": "./lib TestWide", "Twice": "./use TestFour"}, by)

	// The push: the code moves down its file, and a test beside it changes.
	code, err := os.ReadFile(filepath.Join(dir, "lib", "lib.go"))
	require.NoError(t, err)
	moved := strings.Replace(string(code), "package lib\n", "package lib\n\n// Moved.\nvar _ = 0\n", 1)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lib", "lib.go"), []byte(moved), 0o600))
	tests, err := os.ReadFile(filepath.Join(dir, "lib", "lib_test.go"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lib", "lib_test.go"), append(tests, "\nfunc TestNew(t *testing.T) {}\n"...), 0o600))

	covered, baselines := ran("cover: run one test"), ran("schema: run an importer's tests, unbroken")
	said.Reset()
	second := mutate.OpenHints(store)
	tally, err = mutate.RunAll(t.Context(), plan(), importers, "2m", 2, second, &said)
	require.NoError(t, err, "%s", said.String())
	assert.Len(t, tally.Refused, 5, "%s", said.String())
	assert.Equal(t, 5, tally.Hinted, "%s", said.String())
	stats := second.Stats()
	assert.Equal(t, 5, stats.Refused)
	assert.Zero(t, stats.Missed)
	assert.Equal(t, 5, stats.Kept, "a hint that refused is kept again, with the time its test took now")
	assert.Positive(t, stats.Took)
	assert.Equal(t, covered, ran("cover: run one test"), "the package was measured though hints refused its every edit")
	assert.Equal(t, baselines, ran("schema: run an importer's tests, unbroken"), "the importer ran unbroken though no edit was left to ask it")
	assert.Equal(t, []string{"lib"}, tally.Unmeasured)
	assert.Contains(t, said.String(), "(by TestDouble, as hinted)")
	assert.Contains(t, said.String(), "(by ./use: TestFour, as hinted)")
	assert.Contains(t, said.String(), "a test of theirs that fails with nothing broken was not looked for in this run: lib\n")
	for _, hint := range hintFiles(t, store) {
		assert.Positive(t, hint["alone_ns"], "a hinted test's time alone was not kept")
	}
}

// A hint can only cost time. Whatever a store holds - a test that passes with the edit in, one
// that fails whatever the code, one that is gone, a package that imports nothing of the edit's,
// bytes that are no hint - no edit is refused on it: the edit is asked as if there were no hint,
// and only a test this run watched fail with the edit and pass without it refuses it.
func TestNoHintRefusesAnEditThisRunDidNotSeeATestRefuse(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the tests of a module of its own, once for each edit")
	}
	dir, plan := hintedModule(t)
	importers := map[string][]string{"lib": {"./use"}}
	tests := filepath.Join(dir, "lib", "lib_test.go")
	refusing, err := os.ReadFile(tests)
	require.NoError(t, err)
	// The tests that refuse nothing of Double, with one that fails whatever the code.
	const weakened = "package lib\n\nimport \"testing\"\n\n" +
		"func TestDouble(t *testing.T) {\n\t_ = Double(2)\n}\n\nfunc TestWide(t *testing.T) {\n\tif Wide() != 5 {\n\t\tt.Fatal(\"not five\")\n\t}\n}\n\n" +
		"func TestBroken(t *testing.T) {\n\t_ = Double(2)\n\tt.Fatal(\"broken regardless\")\n}\n"

	for name, forged := range map[string]struct {
		pkg, test string
		raw       string
		unread    int
	}{
		"a test that passes with the edit in":    {pkg: "./lib", test: "TestDouble"},
		"a test that fails whatever the code":    {pkg: "./lib", test: "TestBroken"},
		"a test that is gone":                    {pkg: "./lib", test: "TestGone"},
		"a package that does not import the one": {pkg: "./elsewhere", test: "TestDouble"},
		"a name that is a pattern":               {pkg: "./lib", test: "Test.*", unread: 5},
		"bytes that are no hint":                 {raw: "refused\n", unread: 5},
		"a hint of a later version":              {raw: `{"version":2,"refused":true}`, unread: 5},
	} {
		t.Run(name, func(t *testing.T) {
			// A store with a hint for every edit, as a run wrote it while the tests refused each;
			// then the tests stop refusing Double's, and every hint is forged.
			store := t.TempDir()
			require.NoError(t, os.WriteFile(tests, refusing, 0o600))
			_, err := mutate.RunAll(t.Context(), plan(), importers, "2m", 2, mutate.OpenHints(store), &strings.Builder{})
			require.NoError(t, err)
			files := hintFiles(t, store)
			require.Len(t, files, 5)
			require.NoError(t, os.WriteFile(tests, []byte(weakened), 0o600))
			for path, hint := range files {
				body := forged.raw
				if body == "" {
					hint["by_package"], hint["by_test"] = forged.pkg, forged.test
					raw, err := json.Marshal(hint)
					require.NoError(t, err)
					body = string(raw)
				}
				require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
			}

			var said strings.Builder
			hints := mutate.OpenHints(store)
			tally, err := mutate.RunAll(t.Context(), plan(), importers, "2m", 2, hints, &said)
			require.Error(t, err, "%s", said.String())
			assert.Contains(t, err.Error(), "lib: TestBroken", "the test that fails with nothing broken was not reported")
			assert.Zero(t, tally.Hinted, "a forged hint refused an edit: %s", said.String())
			assert.Zero(t, hints.Stats().Refused)
			assert.Empty(t, tally.Unmeasured)
			refused := map[string]int{}
			for _, m := range tally.Refused {
				refused[m.Func]++
			}
			assert.Equal(t, map[string]int{"Wide": 1, "Twice": 2}, refused, "what the tests refuse, asked with no hint: %s", said.String())
			survived := map[string]int{}
			for _, m := range tally.Survived {
				survived[m.Func]++
			}
			assert.Equal(t, map[string]int{"Double": 2}, survived, "%s", said.String())
			assert.Equal(t, forged.unread, hints.Stats().Unreadable)
		})
	}
}
