package mutate

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A hinted test is allowed what every test is: four times what it took alone and ten seconds,
// and never past -timeout, which is all that bounds one whose time is not known. With no
// -timeout its own allowance still stops it.
func TestAHintedTestIsAllowedAMultipleOfItsTimeAlone(t *testing.T) {
	for name, c := range map[string]struct {
		alone, ceiling time.Duration
		run            time.Duration
		each           map[string]time.Duration
	}{
		"its time alone is known":    {time.Second, 5 * time.Minute, 14 * time.Second, map[string]time.Duration{"TestDouble": 14 * time.Second}},
		"past -timeout":              {time.Minute, 2 * time.Minute, 2 * time.Minute, map[string]time.Duration{"TestDouble": 250 * time.Second}},
		"no -timeout":                {time.Second, 0, 14 * time.Second, map[string]time.Duration{"TestDouble": 14 * time.Second}},
		"its time alone is not kept": {0, 5 * time.Minute, 5 * time.Minute, map[string]time.Duration{}},
	} {
		t.Run(name, func(t *testing.T) {
			got := hint{ByTest: "TestDouble", Alone: c.alone}.allowance(c.ceiling)
			assert.Equal(t, Allowance{Run: c.run, Each: c.each}, got)
		})
	}
}

// A file of the store is a hint for an edit only as this version wrote it for that edit: one of a
// later version, or one kept for another edit, is counted and taken as none.
func TestAFileThatIsNoHintForTheEditIsTakenAsNone(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/kept\n\ngo 1.24\n"), 0o600))
	m := Mutation{File: filepath.Join(dir, "lib", "lib.go"), Func: "Double", What: "+ becomes -", text: "n + n"}
	for name, c := range map[string]struct {
		forge  func(*hint)
		unread int
	}{
		"as it was kept":        {func(*hint) {}, 0},
		"of a later version":    {func(h *hint) { h.Version++ }, 1},
		"kept for another edit": {func(h *hint) { h.Key.Nth++ }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			hints := OpenHints(t.TempDir())
			hints.keep(m, "", "TestDouble", time.Second)
			key, _, err := hints.key(m)
			require.NoError(t, err)
			raw, err := os.ReadFile(hints.path(key))
			require.NoError(t, err)
			var kept hint
			require.NoError(t, json.Unmarshal(raw, &kept))
			c.forge(&kept)
			raw, err = json.Marshal(kept)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(hints.path(key), raw, 0o600))

			got, pkg, ok := hints.of(m)
			assert.Equal(t, c.unread, hints.Stats().Unreadable)
			if c.unread > 0 {
				assert.False(t, ok, "a file that is no hint for the edit was read as one: %+v", got)
				return
			}
			require.True(t, ok)
			assert.Equal(t, hint{Version: hintVersion, Key: key, ByPackage: "./lib", ByTest: "TestDouble", Alone: time.Second}, got)
			assert.Equal(t, "./lib", pkg)
		})
	}
}

// Edits alike in function, what they do and the text they are made in are told apart by their
// order in the file, whatever order they were planned in: a hint kept for the second is the
// second's in the next run too.
func TestEditsAlikeAreNumberedInTheOrderOfTheFile(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/alike\n\ngo 1.24\n"), 0o600))
	file := filepath.Join(dir, "lib.go")
	require.NoError(t, os.WriteFile(file, []byte("package lib\n\nfunc Sum(a, b int) int {\n\tif a + b > 9 {\n\t\treturn a + b\n\t}\n\treturn a + b\n}\n\n"+
		"func Other(a, b int) int {\n\treturn a + b\n}\n"), 0o600))
	planned, err := Plan(file, nil)
	require.NoError(t, err)
	nths := func(ms []Mutation) map[int]int {
		byLine := map[int]int{}
		for _, m := range ms {
			if m.What == "+ becomes -" {
				byLine[m.Line] = m.nth
			}
		}
		return byLine
	}
	want := map[int]int{4: 0, 5: 1, 7: 2, 11: 0}
	assert.Equal(t, want, nths(planned), "by line")

	slices.Reverse(planned)
	for i := range planned {
		planned[i].nth = 0
	}
	number(planned)
	assert.Equal(t, want, nths(planned), "by line, planned last first")
}

// A hinted test refuses an edit only where it failed with the edit in and passed without. One
// that did not fail with it - it passed, failed once and not again, or its binary failed and
// named no test - is not run a second time, and neither is one whose run could not be made.
func TestAHintedTestThatDidNotRefuseIsNotRunAgain(t *testing.T) {
	const test = "TestDouble"
	passed := Answer{Outcome: Survived, Said: "--- PASS: TestDouble (0.50s)\n", Took: time.Second}
	broken := errors.New("no room for the run")
	for name, c := range map[string]struct {
		with    Answer
		err     error
		refused bool
		asked   int
	}{
		"failed with the edit":               {with: Answer{Failure: Failure{Test: test}}, refused: true, asked: 2},
		"passed with the edit":               {with: passed, asked: 1},
		"failed once, and not again":         {with: Answer{Outcome: Flaky, Failure: Failure{Test: test}}, asked: 1},
		"its binary failed and named no one": {with: Answer{}, asked: 1},
		"a run that could not be made":       {with: Answer{Failure: Failure{Test: test}}, err: broken, asked: 1},
	} {
		t.Run(name, func(t *testing.T) {
			asked := 0
			got, err := askHinted(test, func(edit bool) (Answer, error) {
				asked++
				if edit {
					return c.with, c.err
				}
				return passed, nil
			})
			require.ErrorIs(t, err, c.err)
			assert.Equal(t, c.asked, asked, "runs of the hinted test")
			if !c.refused {
				assert.Equal(t, Answer{Outcome: Survived}, got)
				return
			}
			assert.Equal(t, Killed, got.Outcome)
			assert.Equal(t, time.Second, got.alone, "what the test took without the edit")
		})
	}
}
