package main

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/spin-stack/go-tools/internal/fetch"
	"github.com/spin-stack/go-tools/internal/gittest"
)

// stdout is what f printed to os.Stdout.
func stdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	was := os.Stdout
	os.Stdout = w
	f()
	os.Stdout = was
	require.NoError(t, w.Close())
	out, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(out)
}

type ciRun struct {
	ID         int64  `json:"id"`
	HeadSHA    string `json:"head_sha"`
	HeadBranch string `json:"head_branch"`
	Event      string `json:"event"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	URL        string `json:"html_url"`
	Attempt    int    `json:"run_attempt"`
}

// fixture is a clone of main with three commits and a pull request's head that has the second's
// tree, and an API whose ci.yml passed on that head (on a dispatch) and, older, on the first
// commit; whose kvm.yml is as the test says; and whose one e2e-verify job logged two tests. The
// command is run in the clone, as the workflow's environment has it.
type fixture struct {
	main  []string // main, main~1, main~2
	pr    string
	same  string // a commit of main's tree, on no branch
	kvm   []ciRun
	newer []ciRun // ci.yml's runs newer than the fixture's own, run 7's jobs a pointer's
	// then is what a run of ci.yml or kvm.yml reads as on each of the next asks that would list
	// it, by its id; its last state stays.
	then map[int64][]ciRun
	// reruns is what a run reads as after each time it is run again, as then has it; a run with
	// none left is refused.
	reruns map[int64][][]ciRun
	// dispatched is the conclusion of the kvm.yml run a dispatch starts, on dispatchedOn.
	dispatched   string
	dispatchedOn string
	// lag is how many asks for kvm.yml's runs after a dispatch do not list its run yet, as
	// GitHub's do not for a few seconds.
	lag   int
	later []ciRun
	// attempts is what the dispatched run reads as on each ask after it is listed: a re-run
	// makes it in_progress again, then its next attempt's conclusion.
	attempts []ciRun
	// dispatchToken is the token a dispatch must carry; the asks carry GH_TOKEN's.
	dispatchToken string
	// ciSkips is a ci.yml dispatch the API takes, its run skipping every lane; without it, refused.
	ciSkips bool
	// before is the statuses a path answers, one an ask, before it answers as it does.
	before  map[string][]int
	asked   []string
	posts   []string // what was asked to run, in order: the path after actions/
	api     string   // the test server
	archive []byte   // run 6's artifact, a zip of a lane's logs
}

func setup(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		return gittest.Run(t, root, args...)
	}
	git("init", "-q", "-b", "main")
	for _, name := range []string{"one", "two", "three"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(name), 0o600))
		git("add", name)
		git("commit", "-q", "-m", name)
	}
	git("checkout", "-q", "-b", "pr", "HEAD~1")
	git("commit", "-q", "--allow-empty", "-m", "rebased")
	git("checkout", "-q", "main")
	f := &fixture{main: []string{git("rev-parse", "main"), git("rev-parse", "main~1"), git("rev-parse", "main~2")}, pr: git("rev-parse", "pr"), same: git("commit-tree", "-m", "of main's tree", "main^{tree}"), dispatchToken: "tok", then: map[int64][]ciRun{}, reruns: map[int64][][]ciRun{}}
	t.Chdir(root)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.asked = append(f.asked, r.URL.RequestURI())
		token := "tok"
		if r.Method == http.MethodPost {
			f.posts = append(f.posts, strings.TrimPrefix(r.URL.Path, "/repos/o/r/actions/"))
			token = f.dispatchToken
		}
		assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		if statuses := f.before[r.URL.Path]; len(statuses) > 0 {
			f.before[r.URL.Path] = statuses[1:]
			http.Error(w, http.StatusText(statuses[0]), statuses[0])
			return
		}
		switch r.URL.Path {
		case "/repos/o/r/actions/workflows/ci.yml/runs":
			_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": f.ciOf(r.URL.Query())})
		case "/repos/o/r/actions/workflows/kvm.yml/runs":
			_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": f.kvmOn(r.URL.Query().Get("head_sha"))})
		case "/repos/o/r/actions/runs/4/jobs", "/repos/o/r/actions/runs/10/jobs":
			_, _ = w.Write([]byte(`{"jobs": [{"id": 41, "name": "short", "conclusion": "success"}, {"id": 42, "name": "e2e-verify:1/1", "conclusion": "success", "html_url": "j42", "labels": ["runs-on/fleet=kvm"]}]}`))
		case "/repos/o/r/actions/runs/7/jobs":
			// ci.yml on main when another run passed on its tree: the plan, and every lane skipped.
			_, _ = w.Write([]byte(`{"jobs": [{"id": 71, "name": "What to run", "conclusion": "success"}, {"id": 72, "name": "e2e-verify:1/1", "conclusion": "skipped"}]}`))
		case "/repos/o/r/actions/runs/6/jobs":
			_, _ = w.Write([]byte(`{"jobs": []}`))
		case "/repos/o/r/actions/runs/3/jobs":
			_, _ = w.Write([]byte(`{"jobs": [{"id": 31, "name": "e2e-verify:1/1"}]}`))
		case "/repos/o/r/actions/jobs/42/logs":
			_, _ = w.Write([]byte("    measure_test.go:40: measure boot_to_running_ms=12345\n--- PASS: TestA (1.50s)\n"))
		case "/repos/o/r/actions/jobs/31/logs":
			_, _ = w.Write([]byte("--- PASS: TestA (1.40s)\n--- FAIL: TestB (2s)\n"))
		default:
			if f.flakesAPI(w, r) || f.dispatchAPI(w, r) {
				return
			}
			// A commit the clone has not: its tree is never the one asked about.
			if strings.HasPrefix(r.URL.Path, "/repos/o/r/commits/") {
				_, _ = w.Write([]byte(`{"commit": {"tree": {"sha": "other"}}}`))
				return
			}
			http.Error(w, "not here", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	f.api = srv.URL
	t.Setenv("GITHUB_API_URL", srv.URL)
	t.Setenv("GITHUB_REPOSITORY", "o/r")
	t.Setenv("GH_TOKEN", "tok")
	t.Setenv("GH_DISPATCH_TOKEN", "")
	t.Setenv("GITHUB_OUTPUT", "")
	t.Setenv("GITHUB_STEP_SUMMARY", "")
	t.Setenv("GITHUB_SHA", "")
	t.Setenv("GITHUB_REF", "")
	return f
}

// flakesAPI answers what flakes asks: run 6 (ci.yml, failed) kept a lane's logs as an artifact;
// kvm's failed runs kept none, and their failed jobs' logs are read instead. False for anything
// else.
func (f *fixture) flakesAPI(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case "/repos/o/r/actions/runs/6/artifacts":
		_, _ = w.Write([]byte(`{"artifacts": [{"name": "ci-lanes-short-6", "archive_download_url": "` + f.api + `/archive/6", "expired": false}, {"name": "old", "archive_download_url": "` + f.api + `/archive/none", "expired": true}, {"name": "deleted", "archive_download_url": "` + f.api + `/archive/gone", "expired": false}]}`))
	case "/archive/gone":
		http.Error(w, "gone", http.StatusGone)
	case "/archive/6":
		_, _ = w.Write(f.archive)
	case "/repos/o/r/actions/runs/30/artifacts", "/repos/o/r/actions/runs/33/artifacts", "/repos/o/r/actions/runs/35/artifacts", "/repos/o/r/actions/runs/36/artifacts":
		_, _ = w.Write([]byte(`{"artifacts": []}`))
	case "/repos/o/r/actions/runs/35/jobs":
		_, _ = w.Write([]byte(`{"jobs": [{"id": 37, "name": "Root lanes", "conclusion": "failure"}]}`))
	case "/repos/o/r/actions/runs/36/jobs":
		// Job 40's log is gone, as last week's are: it says nothing, and 38's is still read.
		_, _ = w.Write([]byte(`{"jobs": [{"id": 40, "name": "Seal", "conclusion": "failure"}, {"id": 38, "name": "Root lanes", "conclusion": "failure"}]}`))
	case "/repos/o/r/actions/jobs/40/logs":
		http.Error(w, "BlobNotFound", http.StatusNotFound)
	case "/repos/o/r/actions/jobs/37/logs":
		_, _ = w.Write([]byte("--- FAIL: TestD (3s)\n"))
	case "/repos/o/r/actions/jobs/38/logs":
		_, _ = w.Write([]byte("--- FAIL: TestD (3s)\n--- FAIL: TestC (1s)\n"))
	case "/repos/o/r/actions/runs/30/jobs":
		_, _ = w.Write([]byte(`{"jobs": [{"id": 31, "name": "e2e-verify:1/1", "conclusion": "failure"}, {"id": 39, "name": "short", "conclusion": "success"}]}`))
	case "/repos/o/r/actions/runs/33/jobs":
		_, _ = w.Write([]byte(`{"jobs": [{"id": 34, "name": "e2e-verify:1/1", "conclusion": "failure"}]}`))
	case "/repos/o/r/actions/jobs/34/logs":
		_, _ = w.Write([]byte("kvm\tRoot lanes\t2026-10-25T12:00:00Z --- FAIL: TestB (3s)\n--- FAIL: TestE (1s)\n"))
	default:
		return false
	}
	return true
}

// tree answers for the commit's tree: main~1 is proven by the pull request's run on the same tree,
// main by nothing, and the answer is proven=true|false either way, written to the workflow's
// output when there is one and said when there is not.
func TestTreeAnswersForTheTree(t *testing.T) {
	f := setup(t)
	var err error
	out := stdout(t, func() { err = run(t.Context(), []string{"tree", "-sha", f.main[1]}) })
	require.NoError(t, err)
	assert.Equal(t, "ci.yml passed on "+f.main[1]+"'s tree: u4: what that run ran is not run again\nproven=true\n", out)

	out = stdout(t, func() { err = run(t.Context(), []string{"tree", "-sha", f.main[0]}) })
	require.NoError(t, err)
	assert.Equal(t, "ci.yml did not pass on "+f.main[0]+"'s tree (failure): u6: every lane\nproven=false\n", out)

	out = stdout(t, func() { err = run(t.Context(), []string{"tree", "-sha", f.main[0], "-events", "push"}) })
	require.NoError(t, err)
	assert.Equal(t, "ci.yml never finished on "+f.main[0]+"'s tree: every lane\nproven=false\n", out)

	output := filepath.Join(t.TempDir(), "output")
	summary := filepath.Join(t.TempDir(), "summary")
	t.Setenv("GITHUB_OUTPUT", output)
	t.Setenv("GITHUB_STEP_SUMMARY", summary)
	t.Setenv("GITHUB_SHA", f.pr)
	out = stdout(t, func() { err = run(t.Context(), []string{"tree"}) })
	require.NoError(t, err)
	assert.Equal(t, "ci.yml passed on "+f.pr+"'s tree: u4: what that run ran is not run again\n", out)
	written, err := os.ReadFile(output)
	require.NoError(t, err)
	assert.Equal(t, "proven=true\n", string(written))
	written, err = os.ReadFile(summary)
	require.NoError(t, err)
	assert.Equal(t, "ci.yml passed on "+f.pr+"'s tree: u4: what that run ran is not run again\n", string(written))
}

// base is what a run on main is of: main~1 is proven, by the pull request's run on its tree; main
// is new since main~1, which is its base - and not main~2, where the last run on main itself
// passed (spin#659); a run not on main is of its branch against main. A main whose history has
// no commit any run passed on is of its last commit; one with no commit before is an error.
func TestBaseIsWhatMainBecameSinceARunPassed(t *testing.T) {
	f := setup(t)
	t.Setenv("GITHUB_REF", "refs/heads/main")
	var err error
	out := stdout(t, func() { err = run(t.Context(), []string{"base", "-sha", f.main[0]}) })
	require.NoError(t, err)
	assert.Equal(t, "main moved since "+f.main[1]+" (u4); every lane, mutate against it\nbase="+f.main[1]+"\n", out)

	out = stdout(t, func() { err = run(t.Context(), []string{"base", "-sha", f.main[1]}) })
	require.NoError(t, err)
	assert.Equal(t, "ci.yml passed on main's tree: u4\nproven=true\n", out)

	out = stdout(t, func() { err = run(t.Context(), []string{"base", "-sha", f.main[0], "-events", "push"}) })
	require.NoError(t, err)
	assert.Equal(t, "none of main's last 3 commits passed in the last 40 runs: the last commit is what is new\nbase="+f.main[1]+"\n", out)

	out = stdout(t, func() { err = run(t.Context(), []string{"base", "-sha", f.main[0], "-events", "push", "-depth", "2"}) })
	require.NoError(t, err)
	assert.Equal(t, "none of main's last 2 commits passed in the last 40 runs: the last commit is what is new\nbase="+f.main[1]+"\n", out)

	out = stdout(t, func() { err = run(t.Context(), []string{"base", "-sha", f.main[2], "-events", "push"}) })
	require.ErrorContains(t, err, "no commit before")
	assert.Empty(t, out)

	out = stdout(t, func() { err = run(t.Context(), []string{"base", "-sha", f.main[0], "-ref", "refs/heads/fix"}) })
	require.NoError(t, err)
	assert.Equal(t, "a dispatch on refs/heads/fix: every lane, mutate against main\nbase=origin/main\n", out)
}

// release refuses unless ci.yml passed on the tree and kvm.yml's newest run on the commit passed,
// and says each answer; the commit may be given short; -also "" asks only the gate.
func TestReleaseIsRefusedUntilBothPassed(t *testing.T) {
	f := setup(t)
	var err error
	out := stdout(t, func() { err = run(t.Context(), []string{"release", "-sha", f.main[1]}) })
	require.ErrorIs(t, err, errRefused)
	assert.Equal(t, "ci.yml passed on "+f.main[1]+"'s tree: u4\n::error::kvm.yml never ran on "+f.main[1]+" from a push to main: a release is made from a commit main tested\n", out)

	f.kvm = []ciRun{{ID: 9, HeadSHA: f.main[1], Event: "push", Status: "completed", Conclusion: "success", URL: "k9"}}
	// By its short sha too: the API's head_sha filter wants the whole of it.
	out = stdout(t, func() { err = run(t.Context(), []string{"release", "-sha", f.main[1][:9]}) })
	require.NoError(t, err)
	// sha=: the commit released, which a workflow reads to build and tag that one and no other.
	assert.Equal(t, "ci.yml passed on "+f.main[1]+"'s tree: u4\nkvm.yml passed on "+f.main[1]+": k9\nsha="+f.main[1]+"\n", out)
	assert.Contains(t, f.asked, "/repos/o/r/actions/workflows/kvm.yml/runs?head_sha="+f.main[1]+"&per_page=40")

	f.kvm = []ciRun{{ID: 9, HeadSHA: f.main[1], Event: "pull_request", Status: "completed", Conclusion: "success", URL: "k9"}}
	out = stdout(t, func() { err = run(t.Context(), []string{"release", "-sha", f.main[1]}) })
	require.ErrorIs(t, err, errRefused)
	assert.Contains(t, out, "kvm.yml never ran")

	out = stdout(t, func() { err = run(t.Context(), []string{"release", "-sha", f.main[0], "-also", ""}) })
	require.ErrorIs(t, err, errRefused)
	assert.Equal(t, "::error::ci.yml did not pass on "+f.main[0]+"'s tree (failure): u6\n", out)
}

// -newest releases the newest commit of main, first-parent from -sha, that the gates passed on
// already: main's head when they did, and the commit behind it when the head has no answer yet.
// Nothing is dispatched, and the commit released is sha=<it>.
func TestReleaseIsCutFromTheNewestCommitThatPassed(t *testing.T) {
	f := setup(t)
	// kvm.yml passed on main~1; ci.yml did not pass on main's head (run 6).
	f.kvm = []ciRun{{ID: 9, HeadSHA: f.main[1], Event: "push", Status: "completed", Conclusion: "success", URL: "k9"}}
	var err error
	out := stdout(t, func() { err = run(t.Context(), []string{"release", "-sha", f.main[0], "-newest", "3"}) })
	require.NoError(t, err)
	assert.Equal(t, f.main[1]+" is what is released: the gates passed on it, one commit before "+f.main[0]+"\n"+
		"ci.yml passed on "+f.main[1]+"'s tree: u4\nkvm.yml passed on "+f.main[1]+": k9\nsha="+f.main[1]+"\n", out)
	assert.NotContains(t, strings.Join(f.asked, " "), "/dispatches", "-newest asks, and makes no answer")

	// The commit asked about is the one that passed: it is released, with no commit named before it.
	out = stdout(t, func() { err = run(t.Context(), []string{"release", "-sha", f.main[1], "-newest", "3"}) })
	require.NoError(t, err)
	assert.Equal(t, f.main[1]+" is what is released: the gates passed on it\n"+
		"ci.yml passed on "+f.main[1]+"'s tree: u4\nkvm.yml passed on "+f.main[1]+": k9\nsha="+f.main[1]+"\n", out)

	// Two back: main's head failed and main~1 has no kvm.yml run, so main~2 is what is released.
	// The gate's runs answer for every commit by tree, and are asked for once however far it walks.
	f = setup(t)
	f.kvm = []ciRun{{ID: 7, HeadSHA: f.main[2], Event: "push", Status: "completed", Conclusion: "success", URL: "k7"}}
	out = stdout(t, func() { err = run(t.Context(), []string{"release", "-sha", f.main[0], "-newest", "3"}) })
	require.NoError(t, err)
	assert.Equal(t, f.main[2]+" is what is released: the gates passed on it, 2 commits before "+f.main[0]+"\n"+
		"ci.yml passed on "+f.main[2]+"'s tree: u3\nkvm.yml passed on "+f.main[2]+": k7\nsha="+f.main[2]+"\n", out)
	assert.Equal(t, 1, strings.Count(strings.Join(f.asked, " "), "/actions/workflows/ci.yml/runs?"))
}

// -newest walks no further than it is given: with none of those commits passed, the release is
// asked of -sha as it was - refused at once, or its missing answers dispatched under -wait.
func TestReleaseFallsBackToItsOwnCommitWhenNoneOfMainPassed(t *testing.T) {
	f := setup(t)
	f.kvm = []ciRun{{ID: 9, HeadSHA: f.main[1], Event: "push", Status: "completed", Conclusion: "success", URL: "k9"}}
	var err error
	// One commit asked about, main's head, whose gate failed: main~1 passed and is not walked to.
	out := stdout(t, func() { err = run(t.Context(), []string{"release", "-sha", f.main[0], "-newest", "1"}) })
	require.ErrorIs(t, err, errRefused)
	assert.Equal(t, "the gates passed on no commit of main from "+f.main[0]+" back one commit: it is what the release is asked of\n"+
		"::error::ci.yml did not pass on "+f.main[0]+"'s tree (failure): u6\n"+
		"::error::kvm.yml never ran on "+f.main[0]+" from a push to main: a release is made from a commit main tested\n", out)

	// Nothing passed, and -wait still makes the answer the commit asked about is missing.
	f = setup(t)
	fastPoll(t)
	f.dispatched, f.dispatchedOn = "success", f.main[1]
	out = stdout(t, func() {
		err = run(soon(t), []string{"release", "-sha", f.main[1], "-newest", "2", "-wait", "1m"})
	})
	require.NoError(t, err)
	assert.Equal(t, "the gates passed on no commit of main from "+f.main[1]+" back 2 commits: it is what the release is asked of\n"+
		"kvm.yml has no answer on "+f.main[1]+": dispatched on main, waiting for it up to 1m0s\n"+
		"ci.yml passed on "+f.main[1]+"'s tree: u4\nkvm.yml passed on "+f.main[1]+": k99\nsha="+f.main[1]+"\n", out)
}

// times is each test's time from the newest run that passed whose e2e-verify jobs logged any -
// run 4's one, not run 3's two; with no such run, none.
func TestTimesAreTheLastGatesThatLoggedAny(t *testing.T) {
	f := setup(t)
	output := filepath.Join(t.TempDir(), "output")
	t.Setenv("GITHUB_OUTPUT", output)
	var err error
	out := stdout(t, func() { err = run(t.Context(), []string{"times"}) })
	require.NoError(t, err)
	assert.Equal(t, "run 4: 1 tests' times\n", out)
	written, err := os.ReadFile(output)
	require.NoError(t, err)
	assert.Equal(t, "times=1.50 TestA\n", string(written))
	assert.Contains(t, f.asked, "/repos/o/r/actions/workflows/ci.yml/runs?per_page=40&status=success")

	t.Setenv("GITHUB_OUTPUT", "")
	out = stdout(t, func() { err = run(t.Context(), []string{"times", "-jobs", "none"}) })
	require.NoError(t, err)
	assert.Equal(t, "run none: 0 tests' times\ntimes=\n", out)
}

// tests: main~1 is answered for by the pull request's run 4 (its tree) and kvm's run 30 (its
// sha); every test their jobs logged is in the record with its job, a job whose log is gone says
// nothing, and the record goes to -out or stdout.
func TestTestsAreWhatTheAnsweringRunsLogged(t *testing.T) {
	f := setup(t)
	// A re-run still going is not an answer yet; the newest that finished is.
	f.kvm = []ciRun{
		{ID: 33, HeadSHA: f.main[1], HeadBranch: "main", Event: "push", Status: "in_progress", URL: "u33"},
		{ID: 30, HeadSHA: f.main[1], HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "failure", URL: "u30"},
	}
	out := filepath.Join(t.TempDir(), "tests.json")
	var err error
	said := stdout(t, func() { err = run(t.Context(), []string{"tests", "-sha", f.main[1], "-out", out}) })
	require.NoError(t, err)
	assert.Equal(t, "2 runs answer for "+f.main[1]+": 3 tests logged\n", said)
	raw, err := os.ReadFile(out)
	require.NoError(t, err)
	var got evidence
	require.NoError(t, json.Unmarshal(raw, &got))
	fleet := evidenceJob{Workflow: "ci.yml", Run: 4, Job: "e2e-verify:1/1", JobURL: "j42", Runner: []string{"runs-on/fleet=kvm"}}
	assert.Equal(t, evidence{
		Commit: f.main[1],
		Runs: []evidenceRun{
			{Workflow: "ci.yml", ID: 4, URL: "u4", Conclusion: "success", Head: f.pr},
			{Workflow: "kvm.yml", ID: 30, URL: "u30", Conclusion: "failure", Head: f.main[1]},
		},
		Tests: []evidenceOf{
			{Name: "TestA", Passed: true, Seconds: 1.5, evidenceJob: fleet},
			{Name: "TestA", Passed: true, Seconds: 1.4, Workflow: "kvm.yml", Run: 30, Job: "e2e-verify:1/1"},
			{Name: "TestB", Passed: false, Seconds: 2, Workflow: "kvm.yml", Run: 30, Job: "e2e-verify:1/1"},
		},
		// What job 42's test timed, beside the machine it ran on.
		Measures: []evidenceMeasure{{Name: "boot_to_running_ms", Value: 12345, evidenceJob: fleet}},
	}, got)
	assert.Contains(t, f.asked, "/repos/o/r/actions/jobs/41/logs", "a job whose log is gone is asked, and says nothing")

	// main's head: the gate's run 6 failed on its tree and logged nothing, and kvm never ran on
	// it - a record of that run and no test, to stdout.
	f.kvm = nil
	said = stdout(t, func() { err = run(t.Context(), []string{"tests", "-sha", f.main[0]}) })
	require.NoError(t, err)
	want, err := json.MarshalIndent(evidence{Commit: f.main[0], Runs: []evidenceRun{{Workflow: "ci.yml", ID: 6, URL: "u6", Conclusion: "failure", Head: f.main[0]}}, Tests: []evidenceOf{}, Measures: []evidenceMeasure{}}, "", "  ")
	require.NoError(t, err)
	assert.Equal(t, "1 runs answer for "+f.main[0]+": 0 tests logged\n"+string(want)+"\n", said)
}

// flakes: run 6 failed TestA on main's tree, which no other run has - red; kvm's TestB failed on
// two runs of main~1's tree and passed on a third - flaky, and a quarantine candidate. The table
// goes to the summary when there is one.
func TestFlakesAreTheTestsThatPassedOnTheSameTree(t *testing.T) {
	f := setup(t)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{"_output/ci-local/short.log": "--- FAIL: TestA (1s)\n", "_output/ci-local/failed": "test\n"} {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	f.archive = buf.Bytes()
	f.kvm = []ciRun{
		{ID: 36, HeadSHA: f.main[2], HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "failure", URL: "u36"},
		{ID: 35, HeadSHA: f.main[2], HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "failure", URL: "u35"},
		{ID: 33, HeadSHA: f.main[1], HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "failure", URL: "u33"},
		{ID: 32, HeadSHA: f.main[1], HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "success", URL: "u32"},
		{ID: 30, HeadSHA: f.main[1], HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "failure", URL: "u30"},
	}
	summaryFile := filepath.Join(t.TempDir(), "summary")
	t.Setenv("GITHUB_STEP_SUMMARY", summaryFile)
	var err error
	out := stdout(t, func() { err = run(t.Context(), []string{"flakes"}) })
	require.NoError(t, err)
	// TestD failed twice in a row on main's tree: red, and no candidate however many times; TestE
	// failed once beside a pass: flaky, and no candidate for once; TestA failed once with nothing
	// else on its tree: once.
	assert.Equal(t, "| test | failed | of runs | branches | verdict |\n| --- | --- | --- | --- | --- |\n"+
		"| kvm.yml: TestB | 2 ([33](u33) [30](u30)) | 9 | main | flaky: did not fail on another run of the same tree |\n"+
		"| kvm.yml: TestD | 2 ([36](u36) [35](u35)) | 9 | main | red: failed on runs in a row |\n"+
		"| ci.yml: TestA | 1 ([6](u6)) | 9 | main | once: no other run of its tree to tell |\n"+
		"| kvm.yml: TestC | 1 ([36](u36)) | 9 | main | flaky: did not fail on another run of the same tree |\n"+
		"| kvm.yml: TestE | 1 ([33](u33)) | 9 | main | flaky: did not fail on another run of the same tree |\n"+
		"flaky more than once, for hack/quarantine.txt or a fix: kvm.yml: TestB\n", out)
	written, err := os.ReadFile(summaryFile)
	require.NoError(t, err)
	assert.Equal(t, 7, strings.Count(string(written), "\n"))
	assert.Contains(t, f.asked, "/repos/o/r/actions/runs/6/artifacts?per_page=100")
	assert.NotContains(t, strings.Join(f.asked, " "), "/archive/none", "an expired artifact is not fetched")
	assert.Contains(t, f.asked, "/archive/gone", "one the API no longer holds is asked for, and says nothing")
	assert.Contains(t, f.asked, "/repos/o/r/actions/jobs/40/logs")
	assert.Contains(t, f.asked, "/repos/o/r/actions/jobs/34/logs")
	assert.NotContains(t, f.asked, "/repos/o/r/actions/jobs/39/logs", "a job that passed has no failure to read")
	assert.NotContains(t, strings.Join(f.asked, " "), "/runs/6/jobs", "a run whose artifact named its failures is not asked for its jobs")

	// Nothing flaky more than once: said so. -also empty asks one workflow.
	f.kvm = nil
	out = stdout(t, func() { err = run(t.Context(), []string{"flakes", "-also", ""}) })
	require.NoError(t, err)
	assert.Contains(t, out, "1 failed tests in 4 runs; none flaky more than once\n")

	// An artifact uploaded unarchived - a run's trace.json - is its one file: read, not refused.
	f.archive = []byte(`{"traceEvents":[]}`)
	err = run(t.Context(), []string{"flakes", "-also", ""})
	require.NoError(t, err)
}

// What is refused before the API is asked: no command, an unknown one, a flag it has not, no
// repository; help is said for the asking. HEAD is the commit when none is named.
func TestWhatIsRefusedBeforeAsking(t *testing.T) {
	f := setup(t)
	for name, tc := range map[string]struct {
		argv  []string
		fails string
		out   string
	}{
		"nothing":         {fails: "a command is needed", out: usage},
		"help":            {argv: []string{"help"}, out: usage},
		"-h":              {argv: []string{"-h"}, out: usage},
		"an unknown one":  {argv: []string{"frob"}, fails: `no command "frob"`},
		"an unknown flag": {argv: []string{"tree", "-nope"}, fails: "flag provided but not defined"},
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			out := stdout(t, func() { err = run(t.Context(), tc.argv) })
			if tc.fails == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.fails)
			}
			assert.Equal(t, tc.out, out)
		})
	}
	t.Setenv("GITHUB_REPOSITORY", "")
	err := run(t.Context(), []string{"tree"})
	require.ErrorContains(t, err, "GITHUB_REPOSITORY")

	t.Setenv("GITHUB_REPOSITORY", "o/r")
	out := stdout(t, func() { err = run(t.Context(), []string{"tree"}) })
	require.NoError(t, err)
	assert.Contains(t, out, f.main[0]+"'s tree", "HEAD is main")

	// A commit the clone has not is asked of the API as given; HEAD outside a clone is nobody's.
	out = stdout(t, func() { err = run(t.Context(), []string{"tree", "-sha", "deadbeef"}) })
	require.NoError(t, err)
	assert.Equal(t, "ci.yml never finished on deadbeef's tree: every lane\nproven=false\n", out)
	t.Chdir(t.TempDir())
	err = run(t.Context(), []string{"tree"})
	require.ErrorContains(t, err, "HEAD")
}

// The token is GH_TOKEN, else GITHUB_TOKEN.
func TestTheTokenIsEitherOfTheTwo(t *testing.T) {
	f := setup(t)
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "tok")
	var err error
	out := stdout(t, func() { err = run(t.Context(), []string{"tree", "-sha", f.main[1]}) })
	require.NoError(t, err)
	assert.Contains(t, out, "proven=true")
}

// An output with lines is a heredoc, one without is name=value; a file that cannot be written is
// an error, since the answer is the output.
func TestAnOutputReachesTheWorkflow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output")
	t.Setenv("GITHUB_OUTPUT", path)
	require.NoError(t, output("a", "1"))
	require.NoError(t, output("b", "x\ny"))
	written, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "a=1\nb<<EOF\nx\ny\nEOF\n", string(written))

	t.Setenv("GITHUB_OUTPUT", "/dev/full")
	require.Error(t, output("a", "1"))
	t.Setenv("GITHUB_OUTPUT", filepath.Join(t.TempDir(), "none", "output"))
	require.Error(t, output("a", "1"))
}

// A gate that left a lane out still passes; asked for the lanes it must have run, a tree it
// passed on is proven only when it ran them, so kvm.yml and a release run what it skipped.
func TestTreeIsProvenOnlyByARunOfTheLanesAsked(t *testing.T) {
	f := setup(t)
	var err error
	out := stdout(t, func() { err = run(t.Context(), []string{"tree", "-sha", f.main[1], "-ran", "e2e-verify,short"}) })
	require.NoError(t, err)
	assert.Equal(t, "ci.yml passed on "+f.main[1]+"'s tree: u4: what that run ran is not run again\nproven=true\n", out)

	out = stdout(t, func() { err = run(t.Context(), []string{"tree", "-sha", f.main[1], "-ran", "e2e-verify,e2e-suites"}) })
	require.NoError(t, err)
	assert.Equal(t, "ci.yml passed on "+f.main[1]+"'s tree without running e2e-suites (u4): every lane\nproven=false\n", out)
}

// A release is cut from a tree its gate ran every lane on: a pass that left one out is refused.
func TestReleaseIsRefusedOnAPassThatLeftALaneOut(t *testing.T) {
	f := setup(t)
	f.kvm = []ciRun{{ID: 9, HeadSHA: f.main[1], Event: "push", Status: "completed", Conclusion: "success", URL: "k9"}}
	var err error
	out := stdout(t, func() { err = run(t.Context(), []string{"release", "-sha", f.main[1], "-ran", "e2e-verify"}) })
	require.NoError(t, err)
	assert.Contains(t, out, "kvm.yml passed on "+f.main[1])

	out = stdout(t, func() { err = run(t.Context(), []string{"release", "-sha", f.main[1], "-ran", "e2e-suites"}) })
	require.ErrorIs(t, err, errRefused)
	assert.Equal(t, "::error::ci.yml passed on "+f.main[1]+"'s tree without running e2e-suites (u4): not a release's proof\nkvm.yml passed on "+f.main[1]+": k9\n", out)
}

// A run that failed is asked nothing of its lanes: it proves nothing either way, and says why as
// a failure, not as a lane it left out.
func TestAFailedRunIsNotAskedWhichLanesItRan(t *testing.T) {
	f := setup(t)
	var err error
	out := stdout(t, func() { err = run(t.Context(), []string{"tree", "-sha", f.main[0], "-ran", "e2e-verify"}) })
	require.NoError(t, err)
	assert.Equal(t, "ci.yml did not pass on "+f.main[0]+"'s tree (failure): u6: every lane\nproven=false\n", out)

	out = stdout(t, func() {
		err = run(t.Context(), []string{"release", "-sha", f.main[0], "-also", "", "-ran", "e2e-verify"})
	})
	require.ErrorIs(t, err, errRefused)
	assert.Equal(t, "::error::ci.yml did not pass on "+f.main[0]+"'s tree (failure): u6\n", out)
}

// ci.yml on main skips every lane when another run passed on its tree, and concludes success. That
// pass points at the older run: tree, release and tests answer with the run that ran the lanes,
// and base takes no pass that left a lane out as main's proof.
func TestAPassThatRanNoLaneAnswersWithTheRunItPointsAt(t *testing.T) {
	f := setup(t)
	f.newer = []ciRun{{ID: 7, HeadSHA: f.main[1], HeadBranch: "main", Event: "schedule", Status: "completed", Conclusion: "success", URL: "u7"}}
	f.kvm = []ciRun{{ID: 9, HeadSHA: f.main[1], Event: "push", Status: "completed", Conclusion: "success", URL: "k9"}}
	var err error
	out := stdout(t, func() { err = run(t.Context(), []string{"release", "-sha", f.main[1], "-ran", "e2e-verify"}) })
	require.NoError(t, err)
	assert.Equal(t, "ci.yml passed on "+f.main[1]+"'s tree: u4\nkvm.yml passed on "+f.main[1]+": k9\nsha="+f.main[1]+"\n", out)

	out = stdout(t, func() { err = run(t.Context(), []string{"tree", "-sha", f.main[1], "-ran", "e2e-verify"}) })
	require.NoError(t, err)
	assert.Equal(t, "ci.yml passed on "+f.main[1]+"'s tree: u4: what that run ran is not run again\nproven=true\n", out)

	file := filepath.Join(t.TempDir(), "tests.json")
	stdout(t, func() {
		err = run(t.Context(), []string{"tests", "-sha", f.main[1], "-also", "", "-ran", "e2e-verify", "-out", file})
	})
	require.NoError(t, err)
	raw, err := os.ReadFile(file)
	require.NoError(t, err)
	var got evidence
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.Equal(t, []evidenceRun{{Workflow: "ci.yml", ID: 4, URL: "u4", Conclusion: "success", Head: f.pr}}, got.Runs)

	// The run just behind the pointer is asked next: one that failed on the tree refuses.
	f.newer = append(f.newer, ciRun{ID: 8, HeadSHA: f.main[1], HeadBranch: "main", Event: "workflow_dispatch", Status: "completed", Conclusion: "failure", URL: "u8"})
	out = stdout(t, func() {
		err = run(t.Context(), []string{"release", "-sha", f.main[1], "-also", "", "-ran", "e2e-verify"})
	})
	require.ErrorIs(t, err, errRefused)
	assert.Equal(t, "::error::ci.yml did not pass on "+f.main[1]+"'s tree (failure): u8\n", out)
	f.newer = f.newer[:1]

	// Without -ran a pass is a pass, the pointer's included: main is proven by it.
	f.newer[0].HeadSHA = f.main[0]
	out = stdout(t, func() {
		err = run(t.Context(), []string{"base", "-sha", f.main[0], "-ref", "refs/heads/main"})
	})
	require.NoError(t, err)
	assert.Equal(t, "ci.yml passed on main's tree: u7\nproven=true\n", out)

	out = stdout(t, func() {
		err = run(t.Context(), []string{"base", "-sha", f.main[0], "-ref", "refs/heads/main", "-ran", "e2e-verify"})
	})
	require.NoError(t, err)
	assert.Equal(t, "main moved since "+f.main[1]+" (u4); every lane, mutate against it\nbase="+f.main[1]+"\n", out)
}

// Given -wait, a release makes the answer it is missing: kvm.yml never ran on the commit, so it
// is dispatched on main, once, and the verdict is asked again when that run has finished.
func TestReleaseDispatchesTheAnswerItIsMissing(t *testing.T) {
	f := setup(t)
	fastPoll(t)
	f.dispatched, f.dispatchedOn = "success", f.main[1]
	var err error
	out := stdout(t, func() { err = run(soon(t), []string{"release", "-sha", f.main[1], "-wait", "1m"}) })
	require.NoError(t, err)
	assert.Equal(t, "kvm.yml has no answer on "+f.main[1]+": dispatched on main, waiting for it up to 1m0s\nci.yml passed on "+f.main[1]+"'s tree: u4\nkvm.yml passed on "+f.main[1]+": k99\nsha="+f.main[1]+"\n", out)
}

// A run that failed is not missing: it is never dispatched again, and the release is refused once
// what was missing has answered. The gate failed on main's tree; kvm.yml, dispatched, failed too.
func TestReleaseNeverDispatchesARunThatFailed(t *testing.T) {
	f := setup(t)
	fastPoll(t)
	f.dispatched, f.dispatchedOn = "failure", f.main[0]
	var err error
	out := stdout(t, func() { err = run(soon(t), []string{"release", "-sha", f.main[0], "-wait", "1m"}) })
	require.ErrorIs(t, err, errRefused)
	assert.Equal(t, "kvm.yml has no answer on "+f.main[0]+": dispatched on main, waiting for it up to 1m0s\n::error::ci.yml did not pass on "+f.main[0]+"'s tree (failure): u6\n::error::kvm.yml did not pass on "+f.main[0]+" (failure): k99\n", out)
	assert.NotContains(t, f.asked, "/repos/o/r/actions/workflows/ci.yml/dispatches")
}

// A dispatch is the app's when GH_DISPATCH_TOKEN is given, so that what re-runs a run that lost
// its machine hears it end; every ask is GH_TOKEN's, which outlives the app's hour.
func TestReleaseDispatchesWithTheDispatchToken(t *testing.T) {
	f := setup(t)
	fastPoll(t)
	t.Setenv("GH_DISPATCH_TOKEN", "app")
	f.dispatchToken = "app"
	f.dispatched, f.dispatchedOn = "success", f.main[1]
	var err error
	stdout(t, func() { err = run(soon(t), []string{"release", "-sha", f.main[1], "-wait", "1m"}) })
	require.NoError(t, err)
	assert.Contains(t, f.asked, "/repos/o/r/actions/workflows/kvm.yml/dispatches")
}

// A dispatched run that failed and is then run again - its jobs that lost their spot machine, as
// its next attempt - is waited for under -rerun: its next attempt is the answer. Without -rerun
// the failure refuses at once.
func TestReleaseWaitsForTheReRunOfARunThatFailed(t *testing.T) {
	for name, tc := range map[string]struct {
		rerun string
		want  error
		line  string
	}{
		"given a minute": {rerun: "1m", line: "kvm.yml passed on %[1]s: k99\nsha=%[1]s\n"},
		"given none":     {rerun: "0", want: errRefused, line: "::error::kvm.yml did not pass on %s (failure): k99\n"},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			fastPoll(t)
			f.dispatched, f.dispatchedOn = "failure", f.main[1]
			run99 := ciRun{ID: 99, HeadSHA: f.main[1], Event: "workflow_dispatch", Status: "completed", Conclusion: "failure", URL: "k99"}
			again, passed := run99, run99
			again.Status, again.Conclusion = "in_progress", ""
			passed.Conclusion = "success"
			f.attempts = []ciRun{run99, run99, run99, again, again, passed}
			var err error
			out := stdout(t, func() {
				err = run(soon(t), []string{"release", "-sha", f.main[1], "-wait", "1m", "-rerun", tc.rerun})
			})
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, "kvm.yml has no answer on "+f.main[1]+": dispatched on main, waiting for it up to 1m0s\nci.yml passed on "+f.main[1]+"'s tree: u4\n"+fmt.Sprintf(tc.line, f.main[1]), out)
		})
	}
}

// -rerun is for a run the release waited on: a failure there at the first ask refuses at once,
// as it did. And a re-run that never comes refuses once -rerun is up, not -wait.
func TestReleaseGivesARerunOnlyToWhatItWaitedOn(t *testing.T) {
	f := setup(t)
	fastPoll(t)
	f.kvm = []ciRun{{ID: 9, HeadSHA: f.main[0], Event: "push", Status: "completed", Conclusion: "success", URL: "k9"}}
	var err error
	start := time.Now()
	out := stdout(t, func() { err = run(soon(t), []string{"release", "-sha", f.main[0], "-wait", "1h", "-rerun", "1h"}) })
	require.ErrorIs(t, err, errRefused)
	assert.Less(t, time.Since(start), time.Minute, "not the hour")
	assert.Equal(t, "::error::ci.yml did not pass on "+f.main[0]+"'s tree (failure): u6\nkvm.yml passed on "+f.main[0]+": k9\n", out)

	f = setup(t)
	fastPoll(t)
	f.dispatched, f.dispatchedOn = "failure", f.main[1]
	start = time.Now()
	stdout(t, func() {
		err = run(soon(t), []string{"release", "-sha", f.main[1], "-wait", "1h", "-rerun", "50ms"})
	})
	require.ErrorIs(t, err, errRefused)
	took := time.Since(start)
	assert.GreaterOrEqual(t, took, 50*time.Millisecond, "it gave the re-run its time")
	assert.Less(t, took, time.Minute, "not the hour")
}

// A run still going is waited for, until -wait is up: then the release is refused with what it saw.
func TestReleaseWaitsForARunStillGoingUntilTheWaitIsUp(t *testing.T) {
	f := setup(t)
	fastPoll(t)
	f.kvm = []ciRun{{ID: 9, HeadSHA: f.main[1], Event: "push", Status: "in_progress", URL: "k9"}}
	var err error
	start := time.Now()
	out := stdout(t, func() { err = run(soon(t), []string{"release", "-sha", f.main[1], "-wait", "50ms"}) })
	require.ErrorIs(t, err, errRefused)
	assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond, "it waited")
	assert.Equal(t, "ci.yml passed on "+f.main[1]+"'s tree: u4\n::error::kvm.yml is still running on "+f.main[1]+" (in_progress): release once it has passed: k9\n", out)
}

// The API's bad moment is ridden out where it is asked, waiting or not: a 500 is asked again, and a
// 4xx stops the release at once. One that outlasts the asking stops it with what the API said.
func TestTheAPIsBadMomentIsNotTheAnswer(t *testing.T) {
	const runs = "/repos/o/r/actions/workflows/ci.yml/runs"
	for name, tc := range map[string]struct {
		before []int
		wait   string
		want   string // the error; none is the release accepted
	}{
		"a 500 while it waits": {before: []int{500, 502}, wait: "1m"},
		"a 403":                {before: []int{403}, wait: "1m", want: "403 Forbidden"},
		"a 500 with no wait":   {before: []int{500}, wait: "0"},
		"a 500 that lasts":     {before: slices.Repeat([]int{500}, 5), wait: "1m", want: "500 Internal Server Error"},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			fastPoll(t)
			fetch.Hurried(t)
			f.dispatched, f.dispatchedOn = "success", f.main[1]
			f.kvm = []ciRun{{ID: 9, HeadSHA: f.main[1], Event: "push", Status: "completed", Conclusion: "success", URL: "k9"}}
			f.before = map[string][]int{runs: tc.before}
			var err error
			out := stdout(t, func() { err = run(soon(t), []string{"release", "-sha", f.main[1], "-wait", tc.wait}) })
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "ci.yml passed on "+f.main[1]+"'s tree: u4\nkvm.yml passed on "+f.main[1]+": k9\nsha="+f.main[1]+"\n", out)
		})
	}
}

// fastPoll asks again at once while the test lasts.
func fastPoll(t *testing.T) {
	t.Helper()
	was := poll
	poll = time.Millisecond
	t.Cleanup(func() { poll = was })
}

// soon is the test's context, over in seconds: a release that waits on for what never comes fails its
// test then, and not when the package's time is up.
func soon(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// GitHub lists a dispatched run a few seconds after the dispatch, and the commit may have runs of
// the workflow that answer nothing - kvm.yml's schedule run: release waits for the run its dispatch
// started, told apart from the ones before it.
func TestReleaseWaitsForTheRunItsDispatchStarted(t *testing.T) {
	f := setup(t)
	fastPoll(t)
	f.kvm = []ciRun{{ID: 8, HeadSHA: f.main[1], Event: "schedule", Status: "completed", Conclusion: "success", URL: "k8"}}
	f.dispatched, f.dispatchedOn, f.lag = "success", f.main[1], 2
	var err error
	out := stdout(t, func() { err = run(soon(t), []string{"release", "-sha", f.main[1], "-wait", "1m"}) })
	require.NoError(t, err)
	assert.Equal(t, "kvm.yml has no answer on "+f.main[1]+": dispatched on main, waiting for it up to 1m0s\nci.yml passed on "+f.main[1]+"'s tree: u4\nkvm.yml passed on "+f.main[1]+": k99\nsha="+f.main[1]+"\n", out)
}

// A dispatch GitHub refuses stops the release with what it said.
func TestReleaseStopsOnARefusedDispatch(t *testing.T) {
	f := setup(t)
	f.kvm = []ciRun{{ID: 9, HeadSHA: f.main[1], Event: "push", Status: "completed", Conclusion: "success", URL: "k9"}}
	err := run(soon(t), []string{"release", "-sha", f.main[1], "-ran", "e2e-suites", "-wait", "1m"})
	require.ErrorContains(t, err, "422")
	require.ErrorContains(t, err, "no ci.yml dispatch is asked in these tests")
}

// A dispatched run that finished and still answers nothing - ci.yml on main skipping the lanes
// again - is not waited on: the release is refused at once, not when the wait is up.
func TestReleaseIsRefusedWhenItsDispatchAnsweredNothing(t *testing.T) {
	f := setup(t)
	fastPoll(t)
	f.ciSkips = true
	f.kvm = []ciRun{{ID: 9, HeadSHA: f.main[1], Event: "push", Status: "completed", Conclusion: "success", URL: "k9"}}
	var err error
	start := time.Now()
	out := stdout(t, func() {
		err = run(soon(t), []string{"release", "-sha", f.main[1], "-ran", "e2e-suites", "-wait", "1h"})
	})
	require.ErrorIs(t, err, errRefused)
	assert.Less(t, time.Since(start), time.Minute, "not the hour")
	assert.Equal(t, "ci.yml has no answer on "+f.main[1]+": dispatched on main, waiting for it up to 1h0m0s\n::error::ci.yml passed on "+f.main[1]+"'s tree without running e2e-suites (u7): not a release's proof\nkvm.yml passed on "+f.main[1]+": k9\n", out)
}

// states is what a run of the commit reads as, ask after ask: each "<status or conclusion>/<attempt>".
func states(run ciRun, as ...string) []ciRun {
	var out []ciRun
	for _, a := range as {
		said, attempt, _ := strings.Cut(a, "/")
		next := run
		next.Status, next.Conclusion = "completed", said
		if said == "in_progress" || said == "pending" {
			next.Status, next.Conclusion = said, ""
		}
		_, _ = fmt.Sscan(attempt, &next.Attempt)
		out = append(out, next)
	}
	return out
}

// The gate's run still going on the commit's tree is waited for, as kvm.yml's is, and nothing is
// dispatched beside it: main's dispatch would be the one run that waits behind it, and the next
// merge's takes that place. Its answer is the release's, a failure too.
func TestReleaseWaitsForTheGatesRunStillGoing(t *testing.T) {
	const events = "workflow_dispatch,push" // which leaves out run 6, main's schedule run that failed
	for name, tc := range map[string]struct {
		on    func(f *fixture) string // the commit the run is of
		older bool                    // a run on main that failed before it
		since bool                    // and one that failed after it
		limit string                  // how many of the newest are asked: with 1, another commit's is newer
		ran   string                  // the lane asked for, which a run on main before it had skipped
		as    []string
		wait  string
		want  string
		ok    bool
	}{
		"on the commit, and it passes": {
			on: func(f *fixture) string { return f.main[0] }, as: []string{"pending/1", "in_progress/1", "in_progress/1", "success/1"},
			wait: "1m", ok: true, want: "ci.yml passed on %[1]s's tree: u10\nkvm.yml passed on %[1]s: k9\nsha=%[1]s\n",
		},
		"on another commit of its tree": {
			on: func(f *fixture) string { return f.same }, as: []string{"in_progress/1", "in_progress/1", "success/1"},
			wait: "1m", ok: true, want: "ci.yml passed on %[1]s's tree: u10\nkvm.yml passed on %[1]s: k9\nsha=%[1]s\n",
		},
		"after one that failed": {
			on: func(f *fixture) string { return f.main[0] }, older: true, as: []string{"in_progress/1", "in_progress/1", "success/1"},
			wait: "1m", ok: true, want: "ci.yml passed on %[1]s's tree: u10\nkvm.yml passed on %[1]s: k9\nsha=%[1]s\n",
		},
		"after one that left a lane out": {
			on: func(f *fixture) string { return f.main[0] }, ran: "e2e-verify", as: []string{"in_progress/1", "in_progress/1", "success/1"},
			wait: "1m", ok: true, want: "ci.yml passed on %[1]s's tree: u10\nkvm.yml passed on %[1]s: k9\nsha=%[1]s\n",
		},
		"behind the newest that are asked": {
			on: func(f *fixture) string { return f.main[0] }, limit: "1", as: []string{"in_progress/1", "in_progress/1", "success/1"},
			wait: "1m", ok: true, want: "ci.yml passed on %[1]s's tree: u10\nkvm.yml passed on %[1]s: k9\nsha=%[1]s\n",
		},
		"but not after one made later failed, which is the answer": {
			on: func(f *fixture) string { return f.main[0] }, since: true, as: append(slices.Repeat([]string{"in_progress/1"}, 9), "success/1"),
			wait: "1m", want: "::error::ci.yml did not pass on %[1]s's tree (failure): u11\nkvm.yml passed on %[1]s: k9\n",
		},
		"and it fails": {
			on: func(f *fixture) string { return f.main[0] }, as: []string{"in_progress/1", "in_progress/1", "failure/1"},
			wait: "1m", want: "::error::ci.yml did not pass on %[1]s's tree (failure): u10\nkvm.yml passed on %[1]s: k9\n",
		},
		"until the wait is up": {
			on: func(f *fixture) string { return f.main[0] }, as: []string{"in_progress/1"},
			wait: "50ms", want: "::error::ci.yml is still running on %[1]s's tree (in_progress): release once it has passed: u10\nkvm.yml passed on %[1]s: k9\n",
		},
		"with no wait": {
			on: func(f *fixture) string { return f.main[0] }, as: []string{"pending/1"},
			wait: "0", want: "::error::ci.yml is still running on %[1]s's tree (pending): release once it has passed: u10\nkvm.yml passed on %[1]s: k9\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			fastPoll(t)
			f.kvm = []ciRun{{ID: 9, HeadSHA: f.main[0], Event: "push", Status: "completed", Conclusion: "success", URL: "k9"}}
			going := ciRun{ID: 10, HeadSHA: tc.on(f), HeadBranch: "main", Event: "push", URL: "u10"}
			f.newer, f.then[10] = []ciRun{going}, states(going, tc.as...)
			if tc.older {
				f.newer = append(f.newer, ciRun{ID: 8, HeadSHA: f.main[0], HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "failure", URL: "u8"})
			}
			if tc.since {
				f.newer = append([]ciRun{{ID: 11, HeadSHA: f.main[0], HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "failure", URL: "u11"}}, f.newer...)
				defer func() { assert.Greater(t, len(f.then[10]), 1, "it was asked for again and again") }()
			}
			args := []string{"release", "-sha", f.main[0], "-events", events, "-wait", tc.wait}
			if tc.ran != "" {
				f.newer = append(f.newer, ciRun{ID: 7, HeadSHA: f.main[0], HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "success", URL: "u7"})
				args = append(args, "-ran", tc.ran)
			}
			if tc.limit != "" {
				f.newer = append([]ciRun{{ID: 12, HeadSHA: "elsewhere", HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "success", URL: "u12"}}, f.newer...)
				args = append(args, "-limit", tc.limit)
			}
			var err error
			out := stdout(t, func() {
				err = run(soon(t), args)
			})
			assert.Equal(t, fmt.Sprintf(tc.want, f.main[0]), out)
			assert.NotContains(t, strings.Join(f.asked, " "), "/dispatches")
			if tc.ok {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, errRefused)
		})
	}
}

// A cancelled run gave no answer: the release has it run again, and not a new
// one, which would be of wherever main is by now. The gate's own, cancelled as the next merge took
// its place; kvm.yml's; one the release dispatched itself; and one cancelled again, once more.
// The API lists it as it was for a moment after that. A cancelled run is no refusal, a run again
// that failed is.
func TestReleaseRunsACancelledRunAgain(t *testing.T) {
	kvmPassed := func(f *fixture) {
		f.kvm = []ciRun{{ID: 9, HeadSHA: f.main[0], Event: "push", Status: "completed", Conclusion: "success", URL: "k9"}}
	}
	gate := func(f *fixture, as ...string) ciRun {
		run := ciRun{ID: 10, HeadSHA: f.main[0], HeadBranch: "main", Event: "push", URL: "u10"}
		f.newer, f.then[10] = []ciRun{run}, states(run, as...)
		return run
	}
	const again = "ci.yml was cancelled on %[1]s before it answered: run again, waiting for it up to 1m0s: u10\n"
	const green = "ci.yml passed on %[1]s's tree: u10\n"
	for name, tc := range map[string]struct {
		setup  func(f *fixture)
		events string
		want   string
		ok     bool
		posts  []string // what was asked for, in order
	}{
		"the gate's": {
			setup: func(f *fixture) {
				kvmPassed(f)
				run := gate(f, "cancelled/1")
				f.reruns[10] = [][]ciRun{states(run, "cancelled/1", "cancelled/1", "in_progress/2", "in_progress/2", "success/2")}
			},
			want: again + green + "kvm.yml passed on %[1]s: k9\nsha=%[1]s\n", ok: true, posts: []string{"runs/10/rerun"},
		},
		"the gate's, cancelled as it was waited for": {
			setup: func(f *fixture) {
				kvmPassed(f)
				run := gate(f, "pending/1", "pending/1", "cancelled/1")
				f.reruns[10] = [][]ciRun{states(run, "success/2")}
			},
			want: again + green + "kvm.yml passed on %[1]s: k9\nsha=%[1]s\n", ok: true, posts: []string{"runs/10/rerun"},
		},
		"the gate's, twice": {
			setup: func(f *fixture) {
				kvmPassed(f)
				run := gate(f, "cancelled/1")
				f.reruns[10] = [][]ciRun{states(run, "in_progress/2", "in_progress/2", "cancelled/2"), states(run, "cancelled/2", "cancelled/2", "success/3")}
			},
			want: again + again + green + "kvm.yml passed on %[1]s: k9\nsha=%[1]s\n", ok: true, posts: []string{"runs/10/rerun", "runs/10/rerun"},
		},
		"the gate's of the events asked for, and not a push's": {
			setup: func(f *fixture) {
				kvmPassed(f)
				run := gate(f, "cancelled/1")
				run.Event = "repository_dispatch"
				f.newer = []ciRun{{ID: 11, HeadSHA: f.main[0], Event: "push", Status: "completed", Conclusion: "cancelled", URL: "u11"}, run}
				f.then[10], f.reruns[10] = states(run, "cancelled/1"), [][]ciRun{states(run, "success/2")}
			},
			events: "repository_dispatch",
			want:   again + green + "kvm.yml passed on %[1]s: k9\nsha=%[1]s\n", ok: true, posts: []string{"runs/10/rerun"},
		},
		"the gate's, which then fails": {
			setup: func(f *fixture) {
				kvmPassed(f)
				run := gate(f, "cancelled/1")
				f.reruns[10] = [][]ciRun{states(run, "failure/2")}
			},
			want: again + "::error::ci.yml did not pass on %[1]s's tree (failure): u10\nkvm.yml passed on %[1]s: k9\n", posts: []string{"runs/10/rerun"},
		},
		"kvm.yml's, which it dispatched": {
			setup: func(f *fixture) {
				gate(f, "success/1")
				f.dispatched, f.dispatchedOn = "cancelled", f.main[0]
				f.reruns[99] = [][]ciRun{states(ciRun{ID: 99, HeadSHA: f.main[0], Event: "workflow_dispatch", URL: "k99"}, "in_progress/2", "success/2")}
			},
			want: "kvm.yml has no answer on %[1]s: dispatched on main, waiting for it up to 1m0s\n" +
				"kvm.yml was cancelled on %[1]s before it answered: run again, waiting for it up to 1m0s: k99\n" +
				green + "kvm.yml passed on %[1]s: k99\nsha=%[1]s\n", ok: true, posts: []string{"workflows/kvm.yml/dispatches", "runs/99/rerun"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			fastPoll(t)
			t.Setenv("GH_DISPATCH_TOKEN", "app")
			f.dispatchToken = "app"
			tc.setup(f)
			var err error
			out := stdout(t, func() {
				err = run(soon(t), []string{"release", "-sha", f.main[0], "-events", cmp.Or(tc.events, "workflow_dispatch,push"), "-wait", "1m"})
			})
			assert.Equal(t, fmt.Sprintf(tc.want, f.main[0]), out)
			assert.Equal(t, tc.posts, f.posts)
			if tc.ok {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, errRefused)
		})
	}
}

// Without -wait a cancelled run is not run again, and the refusal says that it was cancelled. A run
// GitHub does not run again stops the release with what it said.
func TestReleaseRefusesACancelledRunItCannotRunAgain(t *testing.T) {
	f := setup(t)
	fastPoll(t)
	f.kvm = []ciRun{{ID: 9, HeadSHA: f.main[1], Event: "push", Status: "completed", Conclusion: "cancelled", URL: "k9"}}
	var err error
	out := stdout(t, func() { err = run(t.Context(), []string{"release", "-sha", f.main[1]}) })
	require.ErrorIs(t, err, errRefused)
	assert.Equal(t, "ci.yml passed on "+f.main[1]+"'s tree: u4\n::error::kvm.yml was cancelled on "+f.main[1]+" before it answered: k9\n", out)
	assert.Empty(t, f.posts)

	stdout(t, func() { err = run(soon(t), []string{"release", "-sha", f.main[1], "-wait", "1m"}) })
	require.ErrorContains(t, err, "403")
	require.ErrorContains(t, err, "no re-run of it is asked in these tests")
}

// ciOf is ci.yml's runs as the API filters them: status=success is the passed runs, status=completed
// every finished one, and head_sha that commit's own, of which per_page is how many of the newest.
func (f *fixture) ciOf(query url.Values) []ciRun {
	var runs []ciRun
	status, sha := query.Get("status"), query.Get("head_sha")
	for _, run := range append(slices.Clone(f.newer), []ciRun{
		{ID: 6, HeadSHA: f.main[0], HeadBranch: "main", Event: "schedule", Status: "completed", Conclusion: "failure", URL: "u6"},
		{ID: 5, HeadSHA: "elsewhere", Event: "schedule", Status: "completed", Conclusion: "cancelled", URL: "u5"},
		{ID: 4, HeadSHA: f.pr, Event: "workflow_dispatch", Status: "completed", Conclusion: "success", URL: "u4"},
		{ID: 3, HeadSHA: f.main[2], Event: "schedule", Status: "completed", Conclusion: "success", URL: "u3"},
	}...) {
		if run = f.now(run); (status == "" || run.Status == status || run.Conclusion == status) && (sha == "" || run.HeadSHA == sha) {
			runs = append(runs, run)
		}
	}
	if n, err := strconv.Atoi(query.Get("per_page")); err == nil && n < len(runs) {
		runs = runs[:n]
	}
	return runs
}

// kvmRuns is kvm.yml's runs at this ask: the dispatched run once f.lag asks have passed, then
// each of f.attempts in turn.
func (f *fixture) kvmRuns() []ciRun {
	switch {
	case f.later != nil && f.lag == 0:
		f.kvm, f.later = append(f.later, f.kvm...), nil
	case f.later != nil:
		f.lag--
	case len(f.attempts) > 0 && len(f.kvm) > 0:
		f.kvm[0], f.attempts = f.attempts[0], f.attempts[1:]
	}
	return f.kvm
}

// kvmOn is kvm.yml's runs as the API filters them: head_sha is that commit's own runs, which is
// how a release reads them and how -newest tells one commit of main from the next. Empty is every
// run, as flakes asks.
func (f *fixture) kvmOn(sha string) []ciRun {
	var runs []ciRun
	for _, run := range f.kvmRuns() {
		if sha == "" || run.HeadSHA == sha {
			runs = append(runs, f.now(run))
		}
	}
	return runs
}

// now is run as this ask lists it: the next of its states in f.then, and its last one after them.
func (f *fixture) now(run ciRun) ciRun {
	states := f.then[run.ID]
	if len(states) == 0 {
		return run
	}
	if len(states) > 1 {
		f.then[run.ID] = states[1:]
	}
	return states[0]
}

// dispatchAPI answers a dispatch of kvm.yml, whose run f.later holds until f.lag asks have passed,
// and of ci.yml, taken only when f.ciSkips; and a run asked for again, one of f.reruns. False for
// anything else.
func (f *fixture) dispatchAPI(w http.ResponseWriter, r *http.Request) bool {
	var again int64
	if _, err := fmt.Sscanf(r.URL.Path, "/repos/o/r/actions/runs/%d/rerun", &again); err == nil {
		if r.Method != http.MethodPost || len(f.reruns[again]) == 0 {
			http.Error(w, "no re-run of it is asked in these tests", http.StatusForbidden)
			return true
		}
		f.then[again], f.reruns[again] = f.reruns[again][0], f.reruns[again][1:]
		w.WriteHeader(http.StatusCreated)
		return true
	}
	switch r.URL.Path {
	case "/repos/o/r/actions/workflows/kvm.yml/dispatches":
		// The run a dispatch starts, already finished as f.dispatched says. Anything but a POST
		// on main is refused, and the release says so.
		var body struct {
			Ref string `json:"ref"`
		}
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil || body.Ref != "main" {
			http.Error(w, "a dispatch is a POST on main", http.StatusBadRequest)
			return true
		}
		f.later = []ciRun{{ID: 99, HeadSHA: f.dispatchedOn, Event: "workflow_dispatch", Status: "completed", Conclusion: f.dispatched, URL: "k99"}}
		w.WriteHeader(http.StatusNoContent)
	case "/repos/o/r/actions/workflows/ci.yml/dispatches":
		if !f.ciSkips {
			http.Error(w, "no ci.yml dispatch is asked in these tests", http.StatusUnprocessableEntity)
			return true
		}
		// The run it starts skips every lane, as ci.yml on main does when its tree passed.
		f.newer = append(f.newer, ciRun{ID: 7, HeadSHA: f.main[1], HeadBranch: "main", Event: "workflow_dispatch", Status: "completed", Conclusion: "success", URL: "u7"})
		w.WriteHeader(http.StatusNoContent)
	default:
		return false
	}
	return true
}
