package testquality_test

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/spin-stack/go-tools/internal/testquality"
)

func TestMain(m *testing.M) {
	testquality.VetWorker()
	os.Exit(m.Run())
}

func TestTestsThatCannotFailAreFlagged(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), testquality.Analyzer, "cannotfail")
}

// Narrowness: every route to failure this repository uses produces no diagnostic.
func TestTestsThatCanFailAreNotFlagged(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), testquality.Analyzer, "canfail")
}

// A sleep of a second or more in a test's body, closures included, is a wait on the clock; under a
// second, a computed duration and a helper's sleep are not flagged.
func TestLongSleepsInATestAreFlagged(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), testquality.Analyzer, "waits")
}

func TestTestsThatNeverRunAreFlagged(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), testquality.Analyzer, "skipped")
}

// The keys are what every repository's allowlist is written in: the package as a person names it,
// whether the test is in the package or beside it, and a test behind a build tag held too.
func TestFindingsAreKeyedByThePackageAPersonWrites(t *testing.T) {
	// Go starts a test-binary worker per package. Skip the race runtime's exit delay in those workers.
	t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	t.Chdir(filepath.Join("testdata", "mod"))

	findings, err := testquality.Findings(t.Context(), "./...")
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]string{}
	for _, f := range findings {
		got[f.Key()] = filepath.Base(f.Pos.Filename)
	}
	want := map[string]string{
		"example.com/mod/pkg:TestInternal": "internal_test.go",
		"example.com/mod/pkg:TestExternal": "external_test.go",
		"example.com/mod/pkg:TestTagged":   "tagged_test.go",
		"example.com/mod/pkg:TestEndToEnd": "e2e_test.go",
	}
	if !maps.Equal(got, want) {
		t.Errorf("findings = %v, want %v", got, want)
	}
}

// The driver replays findings on a cache hit and invalidates them when the imports change.
func TestCachedFindingsFollowADependencyChange(t *testing.T) {
	t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	t.Chdir(t.TempDir())
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/cachetest\n\ngo 1.27.0\n")
	if err := os.Mkdir("duration", 0700); err != nil {
		t.Fatal(err)
	}
	write("duration/value.go", "package duration\nconst Wait = 2_000_000_000\n")
	write("wait_test.go", `package cachetest

import (
	"testing"
	"time"

	"example.com/cachetest/duration"
)

func TestWait(t *testing.T) {
	time.Sleep(duration.Wait)
	if testing.Short() {
		t.Fatal("short")
	}
}
`)
	find := func() []testquality.Finding {
		t.Helper()
		findings, err := testquality.Findings(t.Context(), ".")
		if err != nil {
			t.Fatal(err)
		}
		return findings
	}

	cold := find()
	if len(cold) != 1 || cold[0].Key() != "example.com/cachetest:TestWait" {
		t.Fatalf("first findings = %v, want a finding for TestWait", cold)
	}
	if warm := find(); !reflect.DeepEqual(warm, cold) {
		t.Fatalf("cached findings = %v, want %v", warm, cold)
	}
	write("duration/value.go", "package duration\nconst Wait = 10\n")
	if changed := find(); len(changed) != 0 {
		t.Fatalf("findings after shortening the imported duration = %v", changed)
	}
}
