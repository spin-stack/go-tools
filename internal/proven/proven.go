// Package proven is what a repository's CI already proved about a commit, asked of GitHub's runs
// rather than remembered: which run answers for a commit's tree, what a run on main is of, whether
// a release's commit passed, and how long the last gate that passed took over each test. Each
// answer is a function over the runs and the commits, with a test; the API is read by one small
// client, and what a workflow reads next is written by the command.
//
// A run's answer is a tree's. A pull request's head, rebased onto a main that did not move,
// merges as a commit with the same tree, and the lanes that ran on those bytes do not run again
// for an hour to say the same thing. So a run on another commit with this one's tree answers for
// it, and a run on main's own commit is the ordinary case of that.
package proven

import (
	"context"
	"regexp"
	"slices"
	"strings"
)

// Run is one run of a workflow, as GitHub lists them, the newest first.
type Run struct {
	ID         int64  `json:"id"`
	HeadSHA    string `json:"head_sha"`
	HeadBranch string `json:"head_branch"`
	Event      string `json:"event"`
	Status     string `json:"status"`     // completed, in_progress, queued, ...
	Conclusion string `json:"conclusion"` // success, failure, cancelled, ...; empty until completed
	URL        string `json:"html_url"`
	Attempt    int    `json:"run_attempt"` // 1, and one more each time it is run again
}

const (
	// completed is the status of a run that is over, whatever it concluded.
	completed = "completed"
	// success is a run's or a job's conclusion when it passed.
	success = "success"
)

// Passed is a run that finished and succeeded.
func (r Run) Passed() bool { return r.Status == completed && r.Conclusion == success }

// Over is a run that has nothing more to say, whatever it concluded: any other's answer is coming.
func (r Run) Over() bool { return r.Status == completed }

// Cancelled is a run that was stopped before it answered: by a person, or by a newer run that took
// its place in the line.
func (r Run) Cancelled() bool { return r.Over() && r.Conclusion == "cancelled" }

// Finished is a run that ran to an answer, success or failure: a cancelled run answered nothing.
func (r Run) Finished() bool {
	return r.Status == completed && (r.Conclusion == success || r.Conclusion == "failure")
}

// Commit is one commit with its tree.
type Commit struct {
	SHA  string
	Tree string
}

// Trees is how a commit's tree is found by its sha: git when the commit is in the clone, the API
// when it is not - a pull request's head is nowhere in a checkout of main.
type Trees func(ctx context.Context, sha string) (string, error)

// Answer is the newest of runs (newest first) that finished on tree - on sha itself, or on another
// commit whose tree it is - and whether there is one. A run cancelled finished nothing and answers
// for nothing; a run still going is not an answer yet; a run of an event not in events is not
// asked. A head whose tree cannot be found - its branch force-pushed and the commit gone - is
// skipped, not fatal: it is one run of forty.
func Answer(ctx context.Context, runs []Run, sha, tree string, events []string, trees Trees) (Run, bool) {
	return newest(ctx, runs, sha, tree, events, trees, func(r Run) bool { return r.Over() && !r.Cancelled() })
}

// Going is the newest of runs (newest first) that is not over yet on tree, found as Answer finds the
// one that is, and whether there is one: its answer is coming, and another run asked for now would
// wait behind it.
func Going(ctx context.Context, runs []Run, sha, tree string, events []string, trees Trees) (Run, bool) {
	return newest(ctx, runs, sha, tree, events, trees, func(r Run) bool { return !r.Over() })
}

// newest is the first of runs that is as asked, of one of events, and on tree.
func newest(ctx context.Context, runs []Run, sha, tree string, events []string, trees Trees, as func(Run) bool) (Run, bool) {
	for _, r := range runs {
		if !as(r) || !slices.Contains(events, r.Event) {
			continue
		}
		if r.HeadSHA == sha {
			return r, true
		}
		if t, err := trees(ctx, r.HeadSHA); err == nil && t == tree {
			return r, true
		}
	}
	return Run{}, false
}

// Base is the newest of main (its first-parent commits, newest first) that one of passed (the
// runs that succeeded, newest first) ran on - by its sha, or by its tree - with that run, and
// whether there is one. The first of main is the commit asked about: when it is the base, it is
// proven and nothing new is to be run.
//
// By tree and not by main's own runs: asked only of runs on main, the base was the last of them
// to pass, and every one that failed since kept it there. Two days and 332 commits behind, the
// diff mutate was asked to cover did not finish in the lane's hour, and no run on main could pass
// again - while every one of those commits had passed, on its pull request's branch, as the same
// tree.
func Base(ctx context.Context, main []Commit, passed []Run, trees Trees) (Commit, Run, bool) {
	bySHA := map[string]Run{}
	for _, r := range passed {
		if _, seen := bySHA[r.HeadSHA]; !seen {
			bySHA[r.HeadSHA] = r
		}
	}
	var byTree map[string]Run
	for _, c := range main {
		if r, ok := bySHA[c.SHA]; ok {
			return c, r, true
		}
		if byTree == nil {
			byTree = map[string]Run{}
			for _, r := range passed {
				t, err := trees(ctx, r.HeadSHA)
				if err != nil {
					continue
				}
				if _, seen := byTree[t]; !seen {
					byTree[t] = r
				}
			}
		}
		if r, ok := byTree[c.Tree]; ok {
			return c, r, true
		}
	}
	return Commit{}, Run{}, false
}

// Verdict is whether a commit may be released, and why in either case: each line is one
// workflow's answer, the refusals marked for the workflow log (::error::).
type Verdict struct {
	Lines []string
	OK    bool
	// Missing is each workflow with no answer on the commit and none coming: never run there, each
	// of its runs cancelled, or the gate's pass left a lane out. A run of it, asked for now, answers.
	// A run that failed is not missing: running it again until it passes would hide what it found.
	Missing []string
	// Running is either workflow still running on the commit: its answer is coming.
	Running bool
	// Failed is each workflow whose answer is a run that finished and did not pass. One that was
	// waited on may yet be run again: a spot re-run makes the failed jobs the run's next attempt.
	Failed []string
}

// Judge is a release's verdict over the gate's answer for the commit's tree - the run, or none -
// and the runs of a second workflow on the commit itself (newest first), when there is one: the
// lanes that run on every push to main, whose newest run on the commit is the answer, since a
// re-run replaces a conclusion; a run cancelled answered nothing, and the one before it is asked.
// left is the lane the gate's pass did not run, empty when it ran them all. going is the gate's run
// on the tree that is not over, newer than the one that failed: none is a Run with no status.
func Judge(sha, workflow string, answer Run, found bool, left string, going Run, also string, alsoRuns []Run) Verdict {
	var v Verdict
	v.OK = true
	switch {
	case found && left == "" && answer.Passed():
		v.Lines = append(v.Lines, workflow+" passed on "+sha+"'s tree: "+answer.URL)
	case going.Status != "":
		v.OK = false
		v.Running = true
		v.Lines = append(v.Lines, "::error::"+workflow+" is still running on "+sha+"'s tree ("+going.Status+"): release once it has passed: "+going.URL)
	case !found:
		v.OK = false
		v.Missing = append(v.Missing, workflow)
		v.Lines = append(v.Lines, "::error::"+workflow+" never finished on "+sha+"'s tree: dispatch it on main (or on the branch it came from)")
	case left != "":
		v.OK = false
		v.Missing = append(v.Missing, workflow)
		v.Lines = append(v.Lines, "::error::"+workflow+" passed on "+sha+"'s tree without running "+left+" ("+answer.URL+"): not a release's proof")
	default:
		v.OK = false
		v.Failed = append(v.Failed, workflow)
		v.Lines = append(v.Lines, "::error::"+workflow+" did not pass on "+sha+"'s tree ("+answer.Conclusion+"): "+answer.URL)
	}
	if also == "" {
		return v
	}
	var last Run // the newest that was not cancelled
	if i := slices.IndexFunc(alsoRuns, func(r Run) bool { return !r.Cancelled() }); i >= 0 {
		last = alsoRuns[i]
	}
	switch {
	case len(alsoRuns) == 0:
		v.OK = false
		v.Missing = append(v.Missing, also)
		v.Lines = append(v.Lines, "::error::"+also+" never ran on "+sha+" from a push to main: a release is made from a commit main tested")
	case last.Status == "":
		v.OK = false
		v.Missing = append(v.Missing, also)
		v.Lines = append(v.Lines, "::error::"+also+" was cancelled on "+sha+" before it answered: "+alsoRuns[0].URL)
	case last.Passed():
		v.Lines = append(v.Lines, also+" passed on "+sha+": "+last.URL)
	case last.Over():
		v.OK = false
		v.Failed = append(v.Failed, also)
		v.Lines = append(v.Lines, "::error::"+also+" did not pass on "+sha+" ("+last.Conclusion+"): "+last.URL)
	default:
		v.OK = false
		v.Running = true
		v.Lines = append(v.Lines, "::error::"+also+" is still running on "+sha+" ("+last.Status+"): release once it has passed: "+last.URL)
	}
	return v
}

// took is go test's line for a test that ended, with how long it took.
var took = regexp.MustCompile(`--- (?:PASS|FAIL): (\S+) \(([0-9.]+)s\)`)

// Times is each test's time in a job's log, as "<seconds> <test>" lines in the order the tests
// ended - what a split of the tests by measured time reads. A subtest's line is one too, as go
// test prints it indented under its parent.
func Times(log string) []string {
	var out []string
	for _, m := range took.FindAllStringSubmatch(log, -1) { // mutate-exempt: any n < 0 is every match
		out = append(out, m[2]+" "+strings.TrimSpace(m[1]))
	}
	return out
}

// Ran is whether a run's jobs ran each of prefixes - a job whose name starts with it - and every
// such job succeeded; when not, the first prefix it did not, for a person to read. A gate that
// leaves lanes out for a change that cannot reach them still passes, and a pass of that run is
// no proof of a lane it skipped: asked of what it ran, it is.
func Ran(jobs []Job, prefixes []string) (bool, string) {
	for _, p := range prefixes {
		if p == "" {
			continue
		}
		seen := false
		for _, j := range jobs {
			if !strings.HasPrefix(j.Name, p) {
				continue
			}
			if j.Conclusion != success {
				return false, p
			}
			seen = true
		}
		if !seen {
			return false, p
		}
	}
	return true, ""
}
