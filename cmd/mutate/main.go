// Command mutate breaks what a change touched and reports the edits no test refused.
//
// A repository runs it as a Go tool (`tool github.com/spin-stack/go-tools/cmd/mutate` in its
// go.mod, `go tool mutate`), from anywhere in its module. What its tests need besides the code -
// a database they share, say - is the environment's: spin runs it under hack/testpg, which starts
// one PostgreSQL for every test process and says where in a variable. Run in a cgroup systemd
// delegated it (`systemd-run --user --scope -p Delegate=yes`), it starts each test process in a
// child the kernel holds to its memory and its tasks.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/spin-stack/go-tools/internal/interrupt"
	"github.com/spin-stack/go-tools/internal/mutate"
)

func main() {
	os.Exit(run(interrupt.Context(), os.Args[1:], os.Stdout, os.Stderr)) // mutate-exempt: the process's own arguments; run is what the tests drive
}

// run is the command, answering its exit status: 0 when no edit survived, 1 when one did, 2 when
// the edits could not be asked, and 130 when an interrupt or SIGTERM stopped it: what a shell
// answers for a process Ctrl+C ended, so a script tells a run stopped from one that failed.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mutate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	base := fs.String("base", "origin/main", "what the diff is against")
	maxRuns := fs.Int("max", 12, "how many mutations to run, at most: each is a build and a package's tests")
	timeout := fs.String("timeout", "5m", "how long one package's tests may take at most: a test or a run is stopped at four times what it took unbroken, plus 10s, where sooner")
	// 0 is the machine's to say: a test of a database package mostly waits, and half the cores'
	// worth left the rest idle (mutate.NewSlots).
	jobs := fs.Int("j", 0, "how many test processes run at once; 0 for as many as the machine has room for, from half its cores to twice them") // mutate-exempt: how many run at once, not what they say
	// A test binary's memory is bounded by nothing else: -timeout is time, and an edit that makes
	// a loop append for ever has the machine long before it runs out.
	mem := fs.Float64("mem", 0, "how many GiB one test process and what it starts may hold, 0 for its share of the memory free when the run starts, negative for no bound (Linux)") // mutate-exempt: how much a test may hold, not what it says
	staleOnly := fs.Bool("stale-exempts", false, "report every mutate-exempt reason in the tree that covers no edit this tool makes, and fail on one")
	exemptOnly := fs.Bool("exempts", false, "put every edit a mutate-exempt reason in the tree covers to the tests, in place of the diff's, and fail on one a test refuses")
	// Off unless named: a run from scratch is the one that can be trusted with a file a test
	// reads from outside its package (mutate.Cache says why).
	shardOf := fs.String("shard", "", "i/n: ask only the i-th of n shares of the edits, each share whole packages of about the same count of edits; empty for all")
	cacheDir := fs.String("cache", "", "a directory keeping the edits refused, except those stopped for their time, so a run over the same code asks only about the rest, "+
		"and beside them the test that refused each, which a run over other code asks first; empty for none")
	textOf := fs.String("text", "", "comma-separated path.Match patterns, from the repository's root, of the files a package embeds that are SQL: their changed lines are broken too; empty for none")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	text := patterns(*textOf)
	shard, shards, err := parseShard(*shardOf)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}

	if *staleOnly {
		return reportStale(ctx, text, stdout, stderr)
	}
	failed := func(err error) int {
		_, _ = fmt.Fprintln(stderr, err)
		if ctx.Err() != nil {
			return 130
		}
		return 2
	}

	planned, files, err := asked(ctx, *base, *exemptOnly, text, stdout)
	if err != nil {
		return failed(err)
	}
	if shards > 0 {
		of := len(planned)
		planned = mutate.Shard(planned, shard, shards)
		_, _ = fmt.Fprintf(stdout, "mutate: shard %d/%d holds %d of the %d edits\n", shard, shards, len(planned), of)
	}
	if len(planned) == 0 {
		return 0
	}

	// Spread over the changed functions rather than taking the first of each file: a cap that
	// always lands in the same function asks one question many times.
	chosen := mutate.Spread(planned, *maxRuns)
	for i := range chosen {
		chosen[i].ID = i + 1 // mutate-exempt: an edit's ID only tells it from the others, and is never said
	}
	_, _ = fmt.Fprintf(stdout, "mutate: %d mutation(s) planned across %d file(s); running %d\n", len(planned), len(files), len(chosen))

	importers, err := mutate.Importers(ctx)
	if err != nil {
		return failed(err)
	}
	readBy(chosen, importers)

	cache, chosen, known, err := fromCache(ctx, *cacheDir, chosen, importers, stdout)
	if err != nil {
		return failed(err)
	}

	mutate.Share(*jobs, int64(*mem*(1<<30))) // mutate-exempt: how much a test may hold, not what it says
	if err := confine(ctx, stdout); err != nil {
		return failed(err)
	}
	var hints *mutate.Hints
	if cache != nil {
		hints = mutate.OpenHints(*cacheDir)
	}
	started := time.Now()
	t, err := mutate.RunAll(ctx, chosen, importers, *timeout, *jobs, hints, stdout)
	// Whether or not the run could ask every edit: one that failed is the one whose time is asked about.
	reportCosts(stdout, time.Since(started))
	reportHints(stdout, hints)
	if err != nil {
		return failed(err)
	}
	if cache != nil {
		if err := cache.Keep(t.Refused); err != nil {
			return failed(err)
		}
		t.Killed += len(known)
	}
	reportCounts(stdout, t)
	survived := t.Survived
	if *exemptOnly {
		return reportExempted(stdout, t, known)
	}
	if len(survived) == 0 {
		_, _ = fmt.Fprintln(stdout, "OK: every change this broke, a test refused.")
		return 0
	}
	_, _ = fmt.Fprintln(stdout, "\nEach line above marked SURVIVED is code whose behaviour no test holds, in its package or in the ones importing it:")
	for _, m := range survived {
		_, _ = fmt.Fprintf(stdout, "  %s\n", m)
	}
	_, _ = fmt.Fprintln(stdout, "Answer it with a test that refuses the edit, or with `mutate-exempt: <reason>` on the line "+
		"when the edit changes nothing a caller can see - or, for a function only a lane this run does not "+
		"run can reach (root, KVM, a cloud account), `mutate-lane: <TestName>` in its doc comment, naming "+
		"the lane's test that holds it.")
	return 1
}

// patterns is the -text flag's patterns: none where it is empty.
func patterns(flag string) []string {
	if flag == "" {
		return nil
	}
	return strings.Split(flag, ",")
}

// readBy bounds the tests each edit of a file a package embeds is asked of to the importers
// that can read that file (mutate.Readers), found once a file.
func readBy(chosen []mutate.Mutation, importers map[string][]string) {
	readers := map[string][]string{}
	for i, m := range chosen {
		if m.Pkg == "" {
			continue
		}
		if _, ok := readers[m.File]; !ok {
			readers[m.File] = mutate.Readers(m.Pkg, m.File, importers[m.Pkg])
		}
		chosen[i].Readers = readers[m.File]
	}
}

// reportCounts says how many edits each outcome had, and the packages that had no tests.
func reportCounts(stdout io.Writer, t mutate.Tally) {
	_, _ = fmt.Fprintf(stdout, "mutate: %d refused, %d survived, %d did not build, %d in packages with no tests\n",
		t.Killed, len(t.Survived), t.Unbuildable, t.Untested)
	if len(t.Flaky) > 0 {
		// Counted as neither: a test that fails without the edit, or passes with it, says nothing of it.
		_, _ = fmt.Fprintf(stdout, "  %d marked FLAKY above failed only a test that failed for something else: refused by none\n", len(t.Flaky))
	}
	if len(t.UntestedPackages) > 0 {
		// Said rather than counted as a survivor: a package with no tests is a decision
		// somebody made, and this gate is about the tests that exist.
		packages := make([]string, 0, len(t.UntestedPackages))
		for p := range t.UntestedPackages {
			packages = append(packages, p)
		}
		sort.Strings(packages)
		_, _ = fmt.Fprintf(stdout, "  no tests in: %s\n", strings.Join(packages, ", "))
	}
}

// confine holds each test process in a cgroup of its own where this run was delegated one, and
// says which it does either way: a run that should have been given a cgroup and was not reads the
// same as one that was, until a test forks without end.
func confine(ctx context.Context, stdout io.Writer) error {
	dir, err := mutate.Confine(ctx)
	switch {
	case err != nil:
		return err
	case dir != "":
		_, _ = fmt.Fprintf(stdout, "mutate: each test process in a cgroup of its own under %s\n", dir)
	default:
		_, _ = fmt.Fprintf(stdout, "mutate: test memory measured from /proc; run under `systemd-run --user --scope -p Delegate=yes` to have the kernel hold it, and the processes a test starts\n")
	}
	return nil
}

// fromCache splits chosen into the edits to ask about and those the cache in dir says a run over
// the same code refused; with no dir, there is no cache and every edit is asked.
func fromCache(ctx context.Context, dir string, chosen []mutate.Mutation, importers map[string][]string, stdout io.Writer) (*mutate.Cache, []mutate.Mutation, []mutate.Mutation, error) {
	if dir == "" {
		return nil, chosen, nil, nil
	}
	cache, err := mutate.OpenCache(dir)
	if err != nil {
		return nil, nil, nil, err
	}
	fresh, known, err := cache.Known(ctx, chosen, importers)
	if err != nil {
		return nil, nil, nil, err
	}
	_, _ = fmt.Fprintf(stdout, "mutate: %d refused by a run over the same code already (%s); asking about %d\n", len(known), dir, len(fresh))
	return cache, fresh, known, nil
}

// reportCosts says where the run's time went, by what each process was for: the processes of
// one purpose run side by side, so their wall is summed and can pass the run's own.
func reportCosts(stdout io.Writer, took time.Duration) {
	var cpu time.Duration
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', tabwriter.AlignRight) // mutate-exempt: how the columns are spaced, not what they say
	_, _ = fmt.Fprintln(tw, "\tprocesses\twall\tCPU\t")
	for _, c := range mutate.Costs() {
		cpu += c.CPU
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t\n", c.What, c.N, c.Wall.Round(time.Second), c.CPU.Round(time.Second))
	}
	_, _ = fmt.Fprintf(stdout, "mutate: %s, %s of CPU\n", took.Round(time.Second), cpu.Round(time.Second))
	_ = tw.Flush()

	// The tests the edits were put to, where most of a run's time goes: one that takes seconds
	// and reaches much of a change is asked once for each edit in it.
	tests := mutate.TestCosts()
	if len(tests) == 0 {
		return
	}
	_, _ = fmt.Fprintln(stdout, "mutate: the tests asked the longest in all")
	tw = tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0) // mutate-exempt: how the columns are spaced, not what they say
	for _, c := range tests[:min(len(tests), 10)] {
		_, _ = fmt.Fprintf(tw, "  %s\t%s\t%d×\t%s\n", c.Package, c.Test, c.N, c.Took.Round(100*time.Millisecond))
	}
	_ = tw.Flush()
}

// reportHints says what the run's hints did, where it had a store for them: nothing in it is an
// answer, so what it could not read or write is said and fails nothing.
func reportHints(stdout io.Writer, hints *mutate.Hints) {
	if hints == nil {
		return
	}
	sayHints(stdout, hints.Stats())
}

// sayHints is reportHints' lines for what a run's hints counted.
func sayHints(stdout io.Writer, s mutate.HintStats) {
	_, _ = fmt.Fprintf(stdout, "mutate: hints refused %d edit(s) and missed %d, in %s of hinted tests; %d kept for the next run\n",
		s.Refused, s.Missed, s.Took.Round(time.Second), s.Kept)
	if s.Unreadable+s.Unwritten > 0 {
		_, _ = fmt.Fprintf(stdout, "  %d hint(s) could not be read, and were taken as none; %d could not be written\n", s.Unreadable, s.Unwritten)
	}
}

// plan is every edit of the changed lines, and the changed files in order.
func plan(ctx context.Context, changed map[string]map[int]bool, stdout io.Writer) ([]mutate.Mutation, []string, error) {
	files := slices.Sorted(maps.Keys(changed))
	var present []string
	for _, file := range files {
		if _, err := os.Stat(file); err == nil { // a file the change deleted has nothing to break
			present = append(present, file)
		}
	}
	planned, err := editsOf(ctx, present, stdout,
		func(file string) ([]mutate.Mutation, error) { return mutate.Plan(file, changed[file]) },
		func(file, pkg string) ([]mutate.Mutation, error) { return mutate.PlanText(file, pkg, changed[file]) })
	return planned, files, err
}

// editsOf is the edits of files: ofGo's of the Go, and ofText's of the SQL, with the directory
// of the package that embeds it. SQL no package embeds is said to stdout and has none: no build
// has it in, so no test can be asked about it.
func editsOf(ctx context.Context, files []string, stdout io.Writer,
	ofGo func(file string) ([]mutate.Mutation, error), ofText func(file, pkg string) ([]mutate.Mutation, error),
) ([]mutate.Mutation, error) {
	embedders := sync.OnceValues(func() (map[string]string, error) { return mutate.Embedded(ctx) })
	var planned []mutate.Mutation
	for _, file := range files {
		if strings.HasSuffix(file, ".go") {
			edits, err := ofGo(file)
			if err != nil {
				return nil, err
			}
			planned = append(planned, edits...)
			continue
		}
		embedded, err := embedders()
		if err != nil {
			return nil, err
		}
		pkg, ok := embedded[file]
		if !ok {
			_, _ = fmt.Fprintf(stdout, "mutate: %s is of -text, but no package embeds it: no test can be asked about it\n", file)
			continue
		}
		edits, err := ofText(file, pkg)
		if err != nil {
			return nil, err
		}
		planned = append(planned, edits...)
	}
	return planned, nil
}

// reportStale lists every reason over nothing this tool breaks, in the tracked Go that is not a
// test and the tracked SQL text names, and answers the exit status: 0 when there is none.
func reportStale(ctx context.Context, text []string, stdout, stderr io.Writer) int {
	files, err := tracked(ctx, text)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	stale := 0
	for _, file := range files {
		staleIn := mutate.StaleExempts
		if !strings.HasSuffix(file, ".go") {
			staleIn = mutate.StaleTextExempts
		}
		lines, err := staleIn(file)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 2
		}
		for _, line := range lines {
			stale++
			_, _ = fmt.Fprintf(stdout, "  %s:%d\n", file, line)
		}
	}
	if stale > 0 {
		_, _ = fmt.Fprintf(stdout, "\n%d mutate-exempt reason(s) above cover no edit this tool makes: nothing would be broken on\n"+
			"their line or the one under it, so they explain nothing. Remove them.\n", stale)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "OK: every mutate-exempt reason in %d file(s) covers an edit this tool makes.\n", len(files))
	return 0
}

// tracked is the Go in git that is not a test, and the SQL in git that one of text names: what
// the reasons of the tree are written in.
func tracked(ctx context.Context, text []string) ([]string, error) {
	out, err := exec.CommandContext(ctx, "git", "ls-files", "*.go", ":!:*_test.go").Output()
	if err != nil {
		return nil, fmt.Errorf("mutate: listing the tree: %w", err)
	}
	files := strings.Fields(string(out))
	if len(text) == 0 {
		return files, nil
	}
	out, err = exec.CommandContext(ctx, "git", append([]string{"ls-files", "--"}, text...)...).Output()
	if err != nil {
		return nil, fmt.Errorf("mutate: listing the tree: %w", err)
	}
	for _, file := range strings.Fields(string(out)) {
		if !strings.HasSuffix(file, ".go") {
			files = append(files, file)
		}
	}
	return files, nil
}

// exempted is every edit a mutate-exempt reason in files covers.
func exempted(ctx context.Context, files []string, stdout io.Writer) ([]mutate.Mutation, error) {
	return editsOf(ctx, files, stdout, mutate.Exempted, mutate.ExemptedText)
}

// reportExempted names each reason whose every edit a test refused - the reason says no test can
// tell them from the code, and one does - and answers the exit status: 0 when there is none. A
// reason with an edit that survived, or that no run could answer, is still that edit's answer.
func reportExempted(stdout io.Writer, t mutate.Tally, known []mutate.Mutation) int {
	type reason struct {
		file string
		line int
	}
	holds := map[reason]bool{}
	for _, m := range slices.Concat(t.Survived, t.Inconclusive, t.Flaky) {
		holds[reason{m.File, m.Reason}] = true
	}
	refused := map[reason][]string{}
	for _, m := range slices.Concat(t.Refused, known) {
		if r := (reason{m.File, m.Reason}); !holds[r] {
			refused[r] = append(refused[r], m.What)
		}
	}
	if len(refused) == 0 {
		_, _ = fmt.Fprintln(stdout, "OK: every mutate-exempt reason covers an edit no test refuses.")
		return 0
	}
	lines := make([]string, 0, len(refused))
	for r, edits := range refused {
		sort.Strings(edits)
		lines = append(lines, fmt.Sprintf("%s:%d: %s", r.file, r.line, strings.Join(edits, "; ")))
	}
	sort.Strings(lines)
	_, _ = fmt.Fprintln(stdout, "\nEach mutate-exempt reason below says no test can tell the edits under it from the code, and a test refused every one. Remove it:")
	for _, l := range lines {
		_, _ = fmt.Fprintf(stdout, "  %s\n", l)
	}
	return 1
}

// asked is what a run puts to the tests, and the files it read: with exemptOnly the edits the
// tree's mutate-exempt reasons cover, otherwise those of the change against base. With none, it
// has said why.
func asked(ctx context.Context, base string, exemptOnly bool, text []string, stdout io.Writer) ([]mutate.Mutation, []string, error) {
	if exemptOnly {
		files, err := tracked(ctx, text)
		if err != nil {
			return nil, nil, err
		}
		planned, err := exempted(ctx, files, stdout)
		if err != nil {
			return nil, nil, err
		}
		if len(planned) == 0 {
			_, _ = fmt.Fprintf(stdout, "mutate: no mutate-exempt reason in the %d file(s) covers an edit; nothing to ask.\n", len(files))
		}
		return planned, files, nil
	}
	changed, err := mutate.Changed(ctx, base, text...)
	if err != nil {
		return nil, nil, err
	}
	if len(changed) == 0 {
		nor := ""
		if len(text) > 0 {
			nor = ", nor SQL -text names"
		}
		_, _ = fmt.Fprintf(stdout, "mutate: this change touches no Go file outside its tests%s; nothing to break.\n", nor)
		return nil, nil, nil
	}
	planned, files, err := plan(ctx, changed, stdout)
	if err != nil {
		return nil, nil, err
	}
	if len(planned) == 0 {
		_, _ = fmt.Fprintf(stdout, "mutate: nothing in the %d changed file(s) can be broken in a way that means anything.\n", len(files))
	}
	return planned, files, nil
}

// parseShard reads -shard's i/n, and answers n = 0 for none.
func parseShard(s string) (i, n int, err error) {
	if s == "" {
		return
	}
	if _, err := fmt.Sscanf(s+"\n", "%d/%d\n", &i, &n); err != nil || i < 1 || i > n {
		return 0, 0, fmt.Errorf("mutate: -shard %q is not i/n with 1 <= i <= n", s)
	}
	return i, n, nil
}
