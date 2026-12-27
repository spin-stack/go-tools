// Command proven asks GitHub what a repository's CI already proved about a commit, and writes the
// answer where the workflow reads it ($GITHUB_OUTPUT, or stdout outside one):
//
//	go tool proven tree      proven=true|false: whether the gate passed on the commit's tree
//	go tool proven base      what a run on main is of: proven=true, or base=<commit> for the diff
//	go tool proven release   sha=<commit>, or exits 1: the gate passed on the tree and the push
//	                         lanes on the commit, for -sha or for an earlier commit of main (-newest)
//	go tool proven times     times=<lines>: each test's seconds in the last gate that passed
//	go tool proven flakes    which failed tests are flaky (passed on the same tree) and which were red
//	go tool proven tests     every test the runs that answer for the commit logged, as JSON
//
// The repository is -repo or $GITHUB_REPOSITORY, the commit -sha or $GITHUB_SHA or HEAD, the token
// $GH_TOKEN or $GITHUB_TOKEN, the API $GITHUB_API_URL or github.com's. release starts runs with
// $GH_DISPATCH_TOKEN when it is set. The gate is -workflow, ci.yml by default, and answers for a
// tree by its runs on a schedule or a dispatch (-events).
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spin-stack/go-tools/internal/interrupt"
	"github.com/spin-stack/go-tools/internal/proven"
)

func main() {
	ctx := interrupt.Context()
	err := run(ctx, os.Args[1:]) // mutate-exempt: main's way out; run is what the tests drive
	if err != nil {
		fmt.Fprintf(os.Stderr, "proven: %v\n", err)
		os.Exit(1) // mutate-exempt: a refusal's exit code, which a workflow reads as the step failing
	}
}

const usage = `usage: proven tree|base|release|times|flakes|tests [flags]

  tree     proven=true|false, whether the gate passed on the commit's tree
  base     what a run on main is of: proven=true, or base=<commit> for mutate's diff
  release  sha=<commit>, or refuse (exit 1): the gate passed on the tree and -also's lanes on the
           commit; -newest releases an earlier commit of main that passed rather than wait for -sha
  times    times=<lines>, each test's seconds from the last gate that passed
  flakes   every test that failed in the last -limit runs of -workflow and -also: flaky when it
           did not fail on another run of the same tree, intermittent when on and off along a
           branch, red when it failed on runs in a row, once when nothing else tells
  tests    every test the runs that answer for the commit logged - the gate's by tree, -also's
           by sha - each with its answer, its time and the job that ran it, as JSON to -out

Each takes -repo, -sha, -workflow, -events; -h says the rest.
`

// completed and succeeded are the runs asked for: every one that finished, and those that passed.
var (
	completed = url.Values{"status": {"completed"}}
	succeeded = url.Values{"status": {"success"}}
)

// errRefused is a release the gates do not allow: said already, line by line.
var errRefused = errors.New("refused")

func run(ctx context.Context, argv []string) error {
	if len(argv) == 0 || argv[0] == "help" || argv[0] == "-h" || argv[0] == "--help" {
		fmt.Print(usage)
		if len(argv) == 0 {
			return errors.New("a command is needed")
		}
		return nil
	}
	fs := flag.NewFlagSet("proven "+argv[0], flag.ContinueOnError)
	repo := fs.String("repo", os.Getenv("GITHUB_REPOSITORY"), "owner/name")
	sha := fs.String("sha", os.Getenv("GITHUB_SHA"), "the commit; HEAD when neither is given")
	workflow := fs.String("workflow", "ci.yml", "the gate's workflow file")
	events := fs.String("events", "schedule,workflow_dispatch", "the events whose runs answer for a tree, comma-separated")
	limit := fs.Int("limit", 40, "how many of the newest runs are asked")
	ref := fs.String("ref", os.Getenv("GITHUB_REF"), "base: the run's ref; a run not on -main is of its branch against main")
	mainBranch := fs.String("main", "main", "base: the branch whose history is the base's; release: the ref a missing answer is dispatched on")
	wait := fs.Duration("wait", 0, "release: wait this long for the answers the commit has not yet, running a cancelled run again and dispatching a workflow with none; 0 refuses at once")
	depth := fs.Int("depth", 200, "base: how far back in main's first-parent history a passed run is looked for") // mutate-exempt: a default, as deep as a day on main goes
	also := fs.String("also", "kvm.yml", "release: the workflow that runs on every push to main, asked of the commit itself; empty is none")
	jobs := fs.String("jobs", "e2e-verify", "times: the jobs whose logs hold the tests' times, by the start of their name")
	ran := fs.String("ran", "", "tree, release, tests, base: the jobs, by the start of their name and comma-separated, a run that passed must have run to success to answer for a tree; a gate that left one out proves nothing of it, and an older run on the tree is asked")
	out := fs.String("out", "", "tests: the file the JSON is written to; stdout when empty")
	rerun := fs.Duration("rerun", 0, "release: how long a run waited on that failed is given to be run again - a re-run of what lost its machine - before the release is refused; 0 refuses at once") // mutate-exempt: a re-run given a nanosecond is given none: no re-run starts in it
	newest := fs.Int("newest", 0, "release: release the newest of main's last N commits from -sha, first-parent, that the gates passed on already, dispatching nothing; 0 asks about -sha alone")
	if err := fs.Parse(argv[1:]); err != nil {
		return err
	}
	if *repo == "" {
		return errors.New("-repo or GITHUB_REPOSITORY names the repository")
	}
	if *sha == "" {
		*sha = "HEAD"
	}
	// The whole sha: the API's head_sha filter and a run's head match nothing shorter. A commit
	// the clone has not - a pull request's head - stays as given.
	if out, err := exec.CommandContext(ctx, "git", "rev-parse", "--verify", "--quiet", *sha+"^{commit}").Output(); err == nil { //nolint:gosec // a commit's name, which git refuses when it is not one
		*sha = strings.TrimSpace(string(out))
	} else if *sha == "HEAD" {
		return fmt.Errorf("-sha or GITHUB_SHA names the commit; HEAD: %w", err)
	}
	gh := proven.GitHub{
		API:   cmp.Or(os.Getenv("GITHUB_API_URL"), "https://api.github.com"),
		Repo:  *repo,
		Token: cmp.Or(os.Getenv("GH_TOKEN"), os.Getenv("GITHUB_TOKEN")),
		// An app's token lives an hour and release waits for hours: it dispatches with this one
		// and asks with the job's.
		DispatchToken: os.Getenv("GH_DISPATCH_TOKEN"),
	}
	trees := proven.TreesOf(".", gh)
	ev := strings.Split(*events, ",")
	switch argv[0] {
	case "tree":
		return tree(ctx, gh, trees, *sha, *workflow, ev, *limit, lanes(*ran))
	case "base":
		return base(ctx, gh, trees, *sha, *ref, *mainBranch, *workflow, ev, *limit, *depth, lanes(*ran))
	case "release":
		return release(ctx, gh, trees, *sha, *workflow, ev, *limit, *also, lanes(*ran), *mainBranch, *wait, *rerun, *newest)
	case "times":
		return times(ctx, gh, *workflow, *jobs, *limit)
	case "flakes":
		workflows := []string{*workflow}
		if *also != "" {
			workflows = append(workflows, *also)
		}
		return flakes(ctx, gh, trees, workflows, *limit)
	case "tests":
		return tests(ctx, gh, trees, *sha, *workflow, ev, *limit, *also, *out, lanes(*ran))
	}
	return fmt.Errorf("no command %q; one of tree, base, release, times, flakes, tests", argv[0])
}

// evidence is what the runs that answer for a commit logged of their tests: the record a
// release publishes beside its files, so that a reader with no access to the repository can see
// which test ran on which machine, when, and what it answered.
type evidence struct {
	Commit string        `json:"commit"`
	Runs   []evidenceRun `json:"runs"`
	Tests  []evidenceOf  `json:"tests"`
	// Measures is every number the jobs' tests logged for the record (proven.Measures): what
	// a lane timed, on the machine the job names.
	Measures []evidenceMeasure `json:"measures"`
}

// evidenceRun is one run that answers for the commit: the gate's, found by the commit's tree,
// or the push workflow's, found by the commit itself.
type evidenceRun struct {
	Workflow   string `json:"workflow"`
	ID         int64  `json:"id"`
	URL        string `json:"url"`
	Conclusion string `json:"conclusion"`
	// Head is the commit the run was of: the gate's may be another commit with the same tree.
	Head string `json:"head"`
}

// evidenceOf is one test's answer in one job.
type evidenceOf struct {
	proven.Test
	evidenceJob
}

// evidenceMeasure is one number a job's test logged, with the job that ran it.
type evidenceMeasure struct {
	proven.Measure
	evidenceJob
}

// evidenceJob is where an answer or a measurement was logged.
type evidenceJob struct {
	Workflow string `json:"workflow"`
	Run      int64  `json:"run"`
	Job      string `json:"job"`
	JobURL   string `json:"jobUrl"`
	// Runner is the labels the job asked of its runner; a fleet's names the machine it ran on.
	Runner []string `json:"runner,omitempty"`
}

// tests is every test the answering runs logged, each with the job it ran in: the gate's run
// on the commit's tree, as tree finds it, and the newest run of -also on the commit, as release
// does. A job whose log the API no longer holds says nothing (proven.ErrGone); the runs are in
// the record whether they logged any test or not, so a reader sees what answered.
func tests(ctx context.Context, gh proven.GitHub, trees proven.Trees, sha, workflow string, events []string, limit int, also, out string, ran []string) error {
	t, err := trees(ctx, sha)
	if err != nil {
		return err
	}
	runs, err := gh.Runs(ctx, workflow, completed, limit)
	if err != nil {
		return err
	}
	answer, found, _, err := proof(ctx, gh, runs, sha, t, events, trees, ran)
	if err != nil {
		return err
	}
	var answering []evidenceRun
	if found {
		answering = append(answering, evidenceRun{Workflow: workflow, ID: answer.ID, URL: answer.URL, Conclusion: answer.Conclusion, Head: answer.HeadSHA})
	}
	if also != "" {
		alsoRuns, err := gh.Runs(ctx, also, onCommit(sha), limit)
		if err != nil {
			return err
		}
		for _, r := range alsoRuns {
			if r.Status == "completed" && r.Conclusion != "cancelled" {
				answering = append(answering, evidenceRun{Workflow: also, ID: r.ID, URL: r.URL, Conclusion: r.Conclusion, Head: r.HeadSHA})
				break
			}
		}
	}
	e := evidence{Commit: sha, Runs: answering, Tests: []evidenceOf{}, Measures: []evidenceMeasure{}}
	for _, r := range answering {
		jobs, err := gh.Jobs(ctx, r.ID)
		if err != nil {
			return fmt.Errorf("run %d: %w", r.ID, err)
		}
		for _, j := range jobs {
			log, err := gh.Log(ctx, j.ID)
			if errors.Is(err, proven.ErrGone) {
				continue
			}
			if err != nil {
				return fmt.Errorf("job %d of run %d: %w", j.ID, r.ID, err)
			}
			where := evidenceJob{Workflow: r.Workflow, Run: r.ID, Job: j.Name, JobURL: j.URL, Runner: j.Labels}
			for _, test := range proven.Tests(log) {
				e.Tests = append(e.Tests, evidenceOf{Test: test, evidenceJob: where})
			}
			for _, m := range proven.Measures(log) {
				e.Measures = append(e.Measures, evidenceMeasure{Measure: m, evidenceJob: where})
			}
		}
	}
	b, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	fmt.Printf("%d runs answer for %s: %d tests logged\n", len(e.Runs), sha, len(e.Tests))
	if out == "" {
		_, err = os.Stdout.Write(b)
		return err
	}
	return os.WriteFile(out, b, 0o600)
}

// tree answers whether the gate passed on the commit's tree, for a workflow that then runs only
// the lanes that run did not.
func tree(ctx context.Context, gh proven.GitHub, trees proven.Trees, sha, workflow string, events []string, limit int, ran []string) error {
	t, err := trees(ctx, sha)
	if err != nil {
		return err
	}
	runs, err := gh.Runs(ctx, workflow, completed, limit)
	if err != nil {
		return err
	}
	run, found, missing, err := proof(ctx, gh, runs, sha, t, events, trees, ran)
	if err != nil {
		return err
	}
	if missing != "" {
		fmt.Printf("%s passed on %s's tree without running %s (%s): every lane\n", workflow, sha, missing, run.URL)
		return output("proven", "false")
	}
	switch {
	case found && run.Passed():
		summary(fmt.Sprintf("%s passed on %s's tree: %s: what that run ran is not run again", workflow, sha, run.URL))
		return output("proven", "true")
	case found:
		fmt.Printf("%s did not pass on %s's tree (%s): %s: every lane\n", workflow, sha, run.Conclusion, run.URL)
	default:
		fmt.Printf("%s never finished on %s's tree: every lane\n", workflow, sha)
	}
	return output("proven", "false")
}

// base is what a run on main is of: nothing, when a run that passed has main's tree, else the
// diff from the newest of main's commits one did - what mutate is asked to break - or from the
// commit before when none of the last depth did. A run on another branch is of it against main.
func base(ctx context.Context, gh proven.GitHub, trees proven.Trees, sha, ref, mainBranch, workflow string, events []string, limit, depth int, ran []string) error {
	if ref != "refs/heads/"+mainBranch {
		fmt.Printf("a dispatch on %s: every lane, mutate against %s\n", ref, mainBranch)
		return output("base", "origin/"+mainBranch)
	}
	runs, err := gh.Runs(ctx, workflow, succeeded, limit)
	if err != nil {
		return err
	}
	// A pass that left a lane of ran out is no base: what it skipped was never run on that tree.
	var passed []proven.Run
	for _, r := range runs {
		if !slices.Contains(events, r.Event) {
			continue
		}
		ok, _, err := ranAll(ctx, gh, r, ran)
		if err != nil {
			return err
		}
		if ok {
			passed = append(passed, r)
		}
	}
	history, err := proven.FirstParent(ctx, ".", sha, depth)
	if err != nil {
		return err
	}
	c, run, found := proven.Base(ctx, history, passed, trees)
	switch {
	case found && c.SHA == sha:
		summary(fmt.Sprintf("%s passed on %s's tree: %s", workflow, mainBranch, run.URL))
		return output("proven", "true")
	case found:
		fmt.Printf("%s moved since %s (%s); every lane, mutate against it\n", mainBranch, c.SHA, run.URL)
		return output("base", c.SHA)
	case len(history) > 1:
		fmt.Printf("none of %s's last %d commits passed in the last %d runs: the last commit is what is new\n", mainBranch, len(history), limit)
		return output("base", history[1].SHA)
	}
	return fmt.Errorf("%s has no commit before %s to be the base", mainBranch, sha)
}

// release says the commit a release is made from, or refuses. Given newest, a commit of main that
// passed already is released in place of one whose answers are still to come (passed); with none
// of them passed, and in every case without newest, the commit asked about is (waitFor).
func release(ctx context.Context, gh proven.GitHub, trees proven.Trees, sha, workflow string, events []string, limit int, also string, ran []string, mainBranch string, wait, rerun time.Duration, newest int) error {
	if newest > 0 {
		c, v, err := passed(ctx, gh, trees, sha, workflow, events, limit, also, ran, newest)
		if err != nil {
			return err
		}
		if v.OK {
			return said(v, c.SHA)
		}
	}
	return waitFor(ctx, gh, trees, sha, workflow, events, limit, also, ran, mainBranch, wait, rerun)
}

// said is the verdict, line by line, and then the release's answer: sha=<the commit released>
// for the rest of the workflow to build, attest and tag, or errRefused.
func said(v proven.Verdict, sha string) error {
	for _, line := range v.Lines {
		fmt.Println(line)
	}
	if !v.OK {
		return errRefused
	}
	return output("sha", sha)
}

// waitFor refuses the commit asked about unless the gates passed on it, each refusal said for the
// workflow's log. Given wait, it waits for a run of either still going, and makes the answers that
// are missing and that none is on its way to give (askMissing), until wait is up. A run that failed
// is never asked for again; one that failed while it was waited on is given rerun to be run again,
// as its next attempt.
func waitFor(ctx context.Context, gh proven.GitHub, trees proven.Trees, sha, workflow string, events []string, limit int, also string, ran []string, mainBranch string, wait, rerun time.Duration) error {
	tree, err := trees(ctx, sha)
	if err != nil {
		return err
	}
	commit := proven.Commit{SHA: sha, Tree: tree}
	deadline := time.Now().Add(wait)
	// Each workflow asked for: the runs it had on the commit before, so its new one is told apart.
	before := map[string]map[int64]int{}
	// What had failed at the first ask, which nothing waited on; and since when the verdict has
	// refused for a run that failed later, zero while something is still coming.
	var failedFirst []string
	var asked bool
	var refusedSince time.Time
	round := func() (proven.Verdict, bool, error) {
		// Each workflow's runs on the commit are read once, for the verdict and for what was asked
		// for: a run that finishes between two asks would be over in one and missing from the other.
		own := map[string][]proven.Run{}
		for _, w := range []string{workflow, also} {
			if w == "" {
				continue
			}
			runs, err := gh.Runs(ctx, w, onCommit(sha), limit)
			if err != nil {
				return proven.Verdict{}, false, err
			}
			own[w] = runs
		}
		// Of any status: one that is not over is an answer too, on its way. A run again keeps its
		// place by when it was first made, so the commit's own may be behind the newest.
		runs, err := gh.Runs(ctx, workflow, nil, limit)
		if err != nil {
			return proven.Verdict{}, false, err
		}
		for _, r := range own[workflow] {
			if !slices.ContainsFunc(runs, func(x proven.Run) bool { return x.ID == r.ID }) {
				runs = append(runs, r)
			}
		}
		v, err := verdict(ctx, gh, trees, commit, runs, workflow, events, also, own[also], ran)
		if err != nil {
			return proven.Verdict{}, false, err
		}
		if !asked {
			failedFirst, asked = v.Failed, true
		}
		if wait <= 0 || v.OK { // mutate-exempt: a wait of a nanosecond is no wait anyone asks for
			return v, false, nil
		}
		waiting, err := askMissing(ctx, gh, v, own, before, workflow, events, sha, mainBranch, wait)
		return v, waiting, err
	}
	for {
		v, waiting, err := round()
		if err != nil {
			return err
		}
		// A re-run takes a minute to start: until it has, the run reads failed.
		switch {
		case waiting:
			refusedSince = time.Time{}
		case slices.ContainsFunc(v.Failed, func(w string) bool { return !slices.Contains(failedFirst, w) }):
			if refusedSince.IsZero() {
				refusedSince = time.Now()
			}
			waiting = time.Since(refusedSince) < rerun
		}
		if !waiting || !time.Now().Before(deadline) {
			return said(v, sha)
		}
		if err := pause(ctx); err != nil {
			return err
		}
	}
}

// pause waits poll, or until ctx is done.
func pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(poll):
		return nil
	}
}

// askMissing asks for a run of each workflow v is missing that was not asked for yet, recording in
// before its runs on the commit until then, and says whether an answer is still coming: a run still
// going, or one asked for that is not over. One that was cancelled before it answered is run again,
// as often as that happens: a dispatch would be of wherever mainBranch is by now, and a run on it
// waits in the one place that the next merge's takes. With none to run again, it is dispatched.
func askMissing(ctx context.Context, gh proven.GitHub, v proven.Verdict, own map[string][]proven.Run, before map[string]map[int64]int, workflow string, events []string, sha, mainBranch string, wait time.Duration) (bool, error) {
	waiting := v.Running
	for _, w := range v.Missing {
		if had, sent := before[w]; sent {
			r := since(own[w], had)
			if !r.Over() {
				waiting = true
				continue
			}
			if !r.Cancelled() {
				// Its run is over and it is still missing: the run answered nothing (a gate on main
				// that skipped its lanes again), and waiting more changes nothing.
				continue
			}
		}
		answering := pushed
		if w == workflow {
			answering = events
		}
		if i := slices.IndexFunc(own[w], of(answering)); i >= 0 && own[w][i].Cancelled() {
			if err := gh.Rerun(ctx, own[w][i].ID); err != nil {
				return false, err
			}
			fmt.Printf("%s was cancelled on %s before it answered: run again, waiting for it up to %s: %s\n", w, sha, wait, own[w][i].URL)
		} else {
			if err := gh.Dispatch(ctx, w, mainBranch); err != nil {
				return false, err
			}
			fmt.Printf("%s has no answer on %s: dispatched on %s, waiting for it up to %s\n", w, sha, mainBranch, wait)
		}
		before[w] = attempts(own[w])
		waiting = true
	}
	return waiting, nil
}

// pushed is the events whose runs of also answer for a commit of main.
var pushed = []string{"push", "workflow_dispatch"}

// of is a run of one of events.
func of(events []string) func(proven.Run) bool {
	return func(r proven.Run) bool { return slices.Contains(events, r.Event) }
}

// attempts is each of runs, by its id, at the attempt it is at.
func attempts(runs []proven.Run) map[int64]int {
	at := map[int64]int{}
	for _, r := range runs {
		at[r.ID] = r.Attempt
	}
	return at
}

// since is the newest of runs that is not as it was in had: a run made since, or one of those run
// again. For the few seconds that GitHub takes to list what it was asked for it is no run, which is
// not over either.
func since(runs []proven.Run, had map[int64]int) proven.Run {
	i := slices.IndexFunc(runs, func(r proven.Run) bool {
		attempt, was := had[r.ID]
		return !was || r.Attempt > attempt
	})
	if i < 0 {
		return proven.Run{}
	}
	return runs[i]
}

// poll is how often release asks again while it waits: a lane takes minutes, and every ask is a
// few API calls.
var poll = 30 * time.Second

// passed is the newest of main's last n commits from sha, first-parent, whose gates passed
// already, with its verdict; with none of them passed, OK is false and no commit is named. A
// release is dispatched minutes after a merge, on a head no lane has started on, and then waits
// out a whole run of every lane for what the commit behind it was told an hour ago. That commit
// is main too, and tested, and the wait is the whole of the difference.
//
// Nothing is dispatched here, and the gate's runs are asked for once: a run answers by tree, so
// one list answers for every commit of the history.
func passed(ctx context.Context, gh proven.GitHub, trees proven.Trees, sha, workflow string, events []string, limit int, also string, ran []string, n int) (proven.Commit, proven.Verdict, error) {
	history, err := proven.FirstParent(ctx, ".", sha, n)
	if err != nil {
		return proven.Commit{}, proven.Verdict{}, err
	}
	runs, err := gh.Runs(ctx, workflow, completed, limit)
	if err != nil {
		return proven.Commit{}, proven.Verdict{}, err
	}
	for i, c := range history {
		var alsoRuns []proven.Run
		if also != "" {
			if alsoRuns, err = gh.Runs(ctx, also, onCommit(c.SHA), limit); err != nil {
				return proven.Commit{}, proven.Verdict{}, err
			}
		}
		v, err := verdict(ctx, gh, trees, c, runs, workflow, events, also, alsoRuns, ran)
		if err != nil {
			return proven.Commit{}, proven.Verdict{}, err
		}
		if !v.OK {
			continue
		}
		var before string
		if i > 0 {
			before = ", " + commits(i) + " before " + sha
		}
		fmt.Printf("%s is what is released: the gates passed on it%s\n", c.SHA, before)
		return c, v, nil
	}
	fmt.Printf("the gates passed on no commit of main from %s back %s: it is what the release is asked of\n", sha, commits(len(history)))
	return proven.Commit{}, proven.Verdict{}, nil
}

// commits is how many, for a line a person reads: one commit, or 7 commits.
func commits(n int) string {
	if n == 1 {
		return "one commit"
	}
	return fmt.Sprintf("%d commits", n)
}

// verdict is the release's verdict for one commit now: the gate's answer for its tree among runs
// (proof), or the run that will give one, and also's of alsoRuns, its runs on the commit itself,
// that a push or a dispatch made.
func verdict(ctx context.Context, gh proven.GitHub, trees proven.Trees, c proven.Commit, runs []proven.Run, workflow string, events []string, also string, alsoRuns []proven.Run, ran []string) (proven.Verdict, error) {
	answer, found, left, err := proof(ctx, gh, runs, c.SHA, c.Tree, events, trees, ran)
	if err != nil {
		return proven.Verdict{}, err
	}
	if found && left == "" {
		// Only a run newer than the one that failed says more than it, and none than one that passed.
		runs = runs[:slices.IndexFunc(runs, func(r proven.Run) bool { return r.ID == answer.ID })]
	}
	going, _ := proven.Going(ctx, runs, c.SHA, c.Tree, events, trees)
	alsoRuns = slices.DeleteFunc(slices.Clone(alsoRuns), func(r proven.Run) bool { return !of(pushed)(r) })
	return proven.Judge(c.SHA, workflow, answer, found, left, going, also, alsoRuns), nil
}

// onCommit is the runs query for the commit's own runs.
func onCommit(sha string) url.Values { return url.Values{"head_sha": {sha}} }

// times is each test's time from the newest of the last limit runs that passed whose jobs' logs
// have any: a run proven by another ran no lane, and its logs name no test.
func times(ctx context.Context, gh proven.GitHub, workflow, jobs string, limit int) error {
	runs, err := gh.Runs(ctx, workflow, succeeded, limit)
	if err != nil {
		return err
	}
	for _, r := range runs {
		all, err := gh.Jobs(ctx, r.ID)
		if err != nil {
			return err
		}
		var lines []string
		for _, j := range all {
			if !strings.HasPrefix(j.Name, jobs) {
				continue
			}
			log, err := gh.Log(ctx, j.ID)
			if err != nil {
				return err
			}
			lines = append(lines, proven.Times(log)...)
		}
		if len(lines) > 0 {
			fmt.Printf("run %d: %d tests' times\n", r.ID, len(lines))
			return output("times", strings.Join(lines, "\n"))
		}
	}
	fmt.Println("run none: 0 tests' times")
	return output("times", "")
}

// flakes is every test that failed in the last limit runs of each workflow, judged by its trees
// (proven.Flakes): the failed tests of a run are read from the artifacts it kept - a lane's logs,
// which the fleet keeps only when the lane failed - and, when it kept none, from its failed
// jobs' logs. The table goes to the run's summary and stdout; the tests flaky more than once or
// intermittent are named last, as the candidates for a quarantine.
func flakes(ctx context.Context, gh proven.GitHub, trees proven.Trees, workflows []string, limit int) error {
	var all []proven.Failure
	runsAsked := 0
	for _, w := range workflows {
		runs, err := gh.Runs(ctx, w, completed, limit)
		if err != nil {
			return err
		}
		runsAsked += len(runs)
		failed := map[int64][]string{}
		for _, r := range runs {
			if r.Conclusion != "failure" {
				continue
			}
			tests, err := failedTests(ctx, gh, r.ID)
			if err != nil {
				return fmt.Errorf("run %d: %w", r.ID, err)
			}
			failed[r.ID] = tests
		}
		found, err := proven.Flakes(ctx, runs, failed, trees)
		if err != nil {
			return err
		}
		for i := range found {
			found[i].Test = w + ": " + found[i].Test
		}
		all = append(all, found...)
	}
	// The workflows' failures as one list, most failures first, then by name.
	sort.Slice(all, func(i, j int) bool {
		if len(all[i].Runs) != len(all[j].Runs) {
			return len(all[i].Runs) > len(all[j].Runs)
		}
		return all[i].Test < all[j].Test
	})
	lines := proven.Report(all, runsAsked)
	for _, l := range lines {
		summary(l)
	}
	var candidates []string
	for _, f := range all {
		if (f.Kind == proven.Flaky && len(f.Runs) > 1) || f.Kind == proven.Intermittent {
			candidates = append(candidates, f.Test)
		}
	}
	if len(candidates) == 0 {
		fmt.Printf("%d failed tests in %d runs; none flaky more than once\n", len(all), runsAsked)
		return nil
	}
	fmt.Printf("flaky more than once, for hack/quarantine.txt or a fix: %s\n", strings.Join(candidates, ", "))
	return nil
}

// failedTests is every test a failed run's kept logs say failed: its artifacts, each a zip, else
// its failed jobs' logs. A log or an artifact the API no longer holds says nothing (proven.ErrGone).
func failedTests(ctx context.Context, gh proven.GitHub, run int64) ([]string, error) {
	artifacts, err := gh.Artifacts(ctx, run)
	if err != nil {
		return nil, err
	}
	var tests []string
	for _, a := range artifacts {
		if a.Expired {
			continue
		}
		archive, err := gh.Archive(ctx, a.URL)
		if errors.Is(err, proven.ErrGone) {
			continue
		}
		if err != nil {
			return nil, err
		}
		found, err := proven.FailedIn(archive)
		if err != nil {
			return nil, fmt.Errorf("artifact %s: %w", a.Name, err)
		}
		tests = append(tests, found...)
	}
	if len(tests) > 0 {
		return unique(tests), nil
	}
	jobs, err := gh.Jobs(ctx, run)
	if err != nil {
		return nil, err
	}
	for _, j := range jobs {
		if j.Conclusion != "failure" {
			continue
		}
		log, err := gh.Log(ctx, j.ID)
		if errors.Is(err, proven.ErrGone) {
			continue
		}
		if err != nil {
			return nil, err
		}
		tests = append(tests, proven.Failed(log)...)
	}
	return unique(tests), nil
}

func unique(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range s {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// output hands the workflow one name=value through $GITHUB_OUTPUT - a heredoc when the value has
// lines - or prints it when there is none.
func output(name, value string) error {
	text := name + "=" + value + "\n"
	if strings.Contains(value, "\n") {
		text = name + "<<EOF\n" + value + "\nEOF\n"
	}
	path := os.Getenv("GITHUB_OUTPUT")
	if path == "" {
		fmt.Print(text)
		return nil
	}
	return appendTo(path, text)
}

// summary says line, and writes it to the run's summary when there is one.
func summary(line string) {
	fmt.Println(line)
	if path := os.Getenv("GITHUB_STEP_SUMMARY"); path != "" {
		_ = appendTo(path, line+"\n") // the summary is a courtesy; the answer is the output
	}
}

func appendTo(path, text string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600) //nolint:gosec // the workflow's own file, by its name
	if err != nil {
		return err
	}
	if _, err := f.WriteString(text); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// proof is the run that answers for the commit's tree (proven.Answer) once asked which lanes it
// must have run: the newest that failed, or that passed and ran every one of ran. A pass that ran
// fewer is passed over for an older run on the tree, because a pass can point elsewhere: ci.yml on
// main skips every lane when another run already passed on its tree, and still concludes success.
// When no run on the tree ran them all, the answer is the newest pass with the lane it left out.
func proof(ctx context.Context, gh proven.GitHub, runs []proven.Run, sha, tree string, events []string, trees proven.Trees, ran []string) (proven.Run, bool, string, error) {
	var partial proven.Run
	var missing string
	for rest := runs; ; {
		r, found := proven.Answer(ctx, rest, sha, tree, events, trees)
		if !found {
			return partial, missing != "", missing, nil
		}
		if !r.Passed() {
			return r, true, "", nil
		}
		ok, m, err := ranAll(ctx, gh, r, ran)
		if err != nil {
			return proven.Run{}, false, "", err
		}
		if ok {
			return r, true, "", nil
		}
		if missing == "" {
			partial, missing = r, m
		}
		rest = rest[slices.IndexFunc(rest, func(x proven.Run) bool { return x.ID == r.ID })+1:]
	}
}

// ranAll is whether run ran each of ran's jobs to success (proven.Ran); asked nothing, it is, and
// nothing is fetched.
func ranAll(ctx context.Context, gh proven.GitHub, run proven.Run, ran []string) (bool, string, error) {
	if len(ran) == 0 {
		return true, "", nil
	}
	jobs, err := gh.Jobs(ctx, run.ID)
	if err != nil {
		return false, "", err
	}
	ok, missing := proven.Ran(jobs, ran)
	return ok, missing, nil
}

// lanes is -ran's list: none when it is empty.
func lanes(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}
