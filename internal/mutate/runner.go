package mutate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Tally is what the tests did about every mutation.
type Tally struct {
	Survived []Mutation
	// Refused are completed test failures, which the cache may keep.
	Refused      []Mutation
	Inconclusive []Mutation
	// Flaky failed only a test that failed for something else (confirm): neither refused nor let
	// through, and never kept.
	Flaky                         []Mutation
	Killed, Unbuildable, Untested int
	UntestedPackages              map[string]bool
	// Wrote are the files the tests left, changed or removed where they ran, by their paths in
	// the source, which none of them was written to (Tree).
	Wrote []string
	// Broken are the tests that fail with nothing broken, as "<package dir>: <test>", sorted: of
	// the packages measured, which Unmeasured are not.
	Broken []string
	// Hinted is how many of Killed a hinted test refused (Hints). Unmeasured are the packages,
	// sorted, whose edits hints refused before their own tests were measured (Cover): no test of
	// theirs that fails with nothing broken was looked for.
	Hinted     int
	Unmeasured []string
}

// result is what the tests did about one mutation.
type result struct {
	m      Mutation
	answer Answer
	err    error // the run could not ask the tests at all
}

// RunAll puts every mutation to the tests, jobs at a time, and says each outcome as it comes.
// Each package's mutations are built into one binary (Schemata), run once per mutation;
// an edit the schema could not build is built alone, through an overlay of its own. Each
// package's coverage is measured once, for both. Once ctx is cancelled no edit is asked, and the
// run fails with what cancelled it.
//
// With hints, where it is given any, each edit is asked first of the test
// that refused it in a run before, alone, and every refusal of this run is kept for the next. A
// package's coverage is measured when the first of its edits is asked past its hint, so not at
// all where hints refuse every one that builds; its tests that fail with nothing broken are then
// not looked for, and the run says of which packages.
func RunAll(ctx context.Context, chosen []Mutation, importers map[string][]string, timeout string, jobs int, hints *Hints, w io.Writer) (Tally, error) {
	ceiling, err := time.ParseDuration(timeout)
	if err != nil {
		return Tally{}, fmt.Errorf("mutate: the timeout %q: %w", timeout, err)
	}
	work, err := os.MkdirTemp("", "mutate-")
	if err != nil {
		return Tally{}, err
	}
	defer func() { _ = os.RemoveAll(work) }()

	// One budget of test processes for the whole run, which measuring coverage draws on too: a
	// mutation's run and each package's coverage each had one of their own, and ten mutations
	// measuring ten tests each were a hundred test processes and as many PostgreSQL containers.
	// Each slot is a tree of its own (Tree), which the process holding it runs in. A jobs of 0 is
	// as many as the machine has room for.
	slots := NewSlots(filepath.Join(work, "trees"), jobs)
	// Builds go beside the test processes, as many as the machine has room for (building). What a
	// run measures once and every edit reads - a listing, an importer's binary and its run with
	// nothing broken - is measured under ctx, never under one edit's asking, which ends as soon as
	// another of its importers refuses the edit (first), and would leave the measure failed for all.
	b := &builds{ctx: ctx, work: work, bins: map[string]*importerBinary{}}
	unbroken := NewUnbroken()
	covers := &coverages{by: map[string]*coverage{}, timeout: timeout, slots: slots, unbroken: unbroken}
	byDir, dirs := byPackage(chosen)
	baselines := &importerBaselines{ctx: ctx, byDir: map[string]func() importerBaseline{}, ceiling: ceiling, unbroken: NewUnbroken()}
	listed := &listings{ctx: ctx, by: map[string]func() ([]byte, error){}}
	results := make(chan result)
	var wg sync.WaitGroup
	for i, dir := range dirs {
		wg.Go(func() {
			p := pkgRun{dir: dir, work: filepath.Join(work, strconv.Itoa(i)), timeout: timeout, ceiling: ceiling,
				unbroken: unbroken, slots: slots, builds: b, importers: importers[filepath.ToSlash(dir)], baselines: baselines, listed: listed, hints: hints, results: results, out: w}
			p.run(ctx, byDir[dir], covers)
		})
	}
	go func() { wg.Wait(); close(results) }()

	t := Tally{UntestedPackages: map[string]bool{}}
	unmeasured, firstErr := t.gather(results, hints, unbroken, w)
	sort.Slice(t.Survived, func(i, j int) bool { return t.Survived[i].String() < t.Survived[j].String() })
	// Every process is done, so every tree is back.
	t.Wrote = slots.Wrote()
	if len(t.Wrote) > 0 {
		_, _ = fmt.Fprintf(w, "  the tests left or changed these in their copy of the module, and not in the source: %s\n",
			strings.Join(t.Wrote, ", "))
	}
	// Every package's coverage that is measured at all is by now: every edit is answered.
	for dir, c := range covers.by {
		delete(unmeasured, dir)
		if c.c != nil {
			for test := range c.c.failing {
				t.Broken = append(t.Broken, dir+": "+test)
			}
		}
	}
	t.Unmeasured = slices.Sorted(maps.Keys(unmeasured))
	if len(t.Unmeasured) > 0 {
		_, _ = fmt.Fprintf(w, "  hints refused the edits of these before their tests were measured, so a test of theirs that fails "+
			"with nothing broken was not looked for in this run: %s\n", strings.Join(t.Unmeasured, ", "))
	}
	for _, baseline := range baselines.byDir {
		t.Broken = append(t.Broken, baseline().broken...)
	}
	slices.Sort(t.Broken)
	if ctx.Err() != nil {
		return t, stoppedEarly(ctx)
	}
	// After every edit was asked, so the run says all it can first. A test that fails with nothing
	// broken is asked about no edit, so what it would have refused is let through, and the run
	// that reports it and passes is a green check over a failing test.
	if len(t.Broken) > 0 && firstErr == nil {
		firstErr = fmt.Errorf("mutate: %d test(s) fail with nothing broken, so no edit was asked of them: %s. "+
			"Each failed in this run's copy of the module, as said above: fix it so that it passes there",
			len(t.Broken), strings.Join(t.Broken, ", "))
	}
	if len(t.Inconclusive) != 0 && firstErr == nil {
		firstErr = fmt.Errorf("mutate: %d inconclusive edit(s) hit a build or test limit", len(t.Inconclusive))
	}
	return t, firstErr
}

// gather counts every result as it comes and keeps a hint of each refusal. It returns the packages
// a hint refused an edit of, and the first error that is not an importer's own breakage.
func (t *Tally) gather(results <-chan result, hints *Hints, unbroken *Unbroken, w io.Writer) (map[string]bool, error) {
	unmeasured := map[string]bool{}
	var firstErr error
	for r := range results {
		if r.err != nil {
			if !errors.Is(r.err, errBrokenImporter) {
				firstErr = cmp.Or(firstErr, r.err)
			}
			continue
		}
		t.count(r.m, r.answer, w)
		if r.answer.Outcome != Killed {
			continue
		}
		alone := r.answer.alone
		if alone == 0 && r.answer.Failure.Package == "" {
			alone = unbroken.alone(r.m.Package(), r.answer.Failure.Test)
		}
		hints.keep(r.m, r.answer.Failure.Package, r.answer.Failure.Test, alone)
		if r.answer.hinted {
			unmeasured[r.m.Package()] = true
		}
	}
	return unmeasured, firstErr
}

// count adds what the tests did about m to t, and says it to w.
func (t *Tally) count(m Mutation, a Answer, w io.Writer) {
	switch a.Outcome {
	case Killed:
		t.Killed++
		t.Refused = append(t.Refused, m)
		how := ""
		if a.hinted {
			t.Hinted++
			how = ", as hinted"
		}
		_, _ = fmt.Fprintf(w, "  refused   %s (by %s%s)\n", m, a.Failure, how)
	case Flaky:
		t.Flaky = append(t.Flaky, m)
		how := "passed when asked again"
		if a.Failure.Check == FailsWithout {
			how = "fails without the edit too"
		}
		_, _ = fmt.Fprintf(w, "  FLAKY     %s (%s %s)\n", m, a.Failure, how)
	case Exceeded, TimedOut:
		t.Inconclusive = append(t.Inconclusive, m)
		_, _ = fmt.Fprintf(w, "  INCONCLUSIVE  %s%s\n", m, stoppedBy(a))
	case Unbuildable:
		t.Unbuildable++
		_, _ = fmt.Fprintf(w, "  no edit   %s (does not build)\n", m)
	case Untested:
		t.Untested++
		t.UntestedPackages[m.Package()] = true
	case Survived:
		t.Survived = append(t.Survived, m)
		_, _ = fmt.Fprintf(w, "  SURVIVED  %s\n", m)
	}
}

// stoppedBy is the reason a build or test run could not finish.
func stoppedBy(a Answer) string {
	switch {
	case a.Outcome == Exceeded:
		return fmt.Sprintf(" (stopped at %s)", a.Resource)
	case a.Outcome != TimedOut:
		return ""
	case a.RanPast != "":
		return fmt.Sprintf(" (%s ran past %s, and was stopped)", a.RanPast, a.Allowed.Round(time.Second))
	}
	return fmt.Sprintf(" (its tests ran past %s, and were stopped)", a.Allowed.Round(time.Second))
}

// byPackage is chosen by the directory of its package, and those directories in the order chosen
// first names them.
func byPackage(chosen []Mutation) (map[string][]Mutation, []string) {
	byDir := map[string][]Mutation{}
	var dirs []string
	for _, m := range chosen {
		dir := m.Package()
		if byDir[dir] == nil {
			dirs = append(dirs, dir)
		}
		byDir[dir] = append(byDir[dir], m)
	}
	return byDir, dirs
}

// listings answers each go list over the source once a run: what it reads, the files a package
// has and where it is, no edit changes, and every mutation of a package asked it again.
type listings struct {
	ctx context.Context //nolint:containedctx // the run's, which every listing is measured under
	mu  sync.Mutex
	by  map[string]func() ([]byte, error)
}

// list is go list with args in dir: once a run under the run's context, or where l is nil, each
// time under ctx.
func (l *listings) list(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if l == nil {
		return goList(ctx, dir, args...)
	}
	key := dir + "\x00" + strings.Join(args, "\x00")
	l.mu.Lock()
	listed := l.by[key]
	if listed == nil {
		listed = sync.OnceValues(func() ([]byte, error) { return goList(l.ctx, dir, args...) })
		l.by[key] = listed
	}
	l.mu.Unlock()
	return listed()
}

// goList is go list with args in dir.
func goList(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "go", append([]string{"list"}, args...)...) //nolint:gosec // go list over this repository's packages
	cmd.Dir = dir
	return output("listing", cmd)
}

// importerBaselines shares each original test run between all mutations that reach the importer.
// The caller already holds a tree, so the first check can finish even when every slot is in use.
type importerBaselines struct {
	ctx      context.Context //nolint:containedctx // the run's, which every baseline is measured under
	mu       sync.Mutex
	byDir    map[string]func() importerBaseline
	ceiling  time.Duration
	unbroken *Unbroken
}

type importerBaseline struct {
	usable bool
	broken []string
	err    error
}

var errBrokenImporter = errors.New("an importer's tests fail with nothing broken")

// check is the importer in dir's tests run with nothing broken, measured once: in bin, its test
// binary with a package's schema, where there is one - with no edit switched on it is the original,
// and building the importer again for this took as long as the schema's own build, 72 times over
// in a run of spin's - else built from the source.
func (b *importerBaselines) check(tree *Tree, dir, bin string) importerBaseline {
	b.mu.Lock()
	baseline := b.byDir[dir]
	if baseline == nil {
		baseline = sync.OnceValue(func() importerBaseline { return b.measure(b.ctx, tree, dir, bin) })
		b.byDir[dir] = baseline
	}
	b.mu.Unlock()
	return baseline()
}

func (b *importerBaselines) measure(ctx context.Context, tree *Tree, dir, bin string) importerBaseline {
	name, root, err := importerName(dir)
	if err != nil {
		return importerBaseline{err: err}
	}
	var said strings.Builder
	var answer Answer
	if bin != "" {
		answer, err = askBinary(ctx, tree, "schema: run an importer's tests, unbroken", bin, dir, testEnv(), nil, Allowance{Run: b.ceiling})
		said.WriteString(answer.Said)
	} else if bin, err = tree.bin(); err == nil {
		answer, err = runPackage(ctx, tree, bin, name, dir, root, "an importer's tests, unbroken",
			nil, Allowance{Run: b.ceiling}, "", &said)
	}
	if err != nil {
		return importerBaseline{err: err}
	}
	switch answer.Outcome {
	case Survived:
		b.unbroken.recordWhole(dir, answer.Took)
		b.unbroken.recordTests(dir, testTimes(answer.Said))
		return importerBaseline{usable: true}
	case Unbuildable:
		// An importer without a runnable original cannot give a verdict on an edit.
		return importerBaseline{}
	case Exceeded, TimedOut:
		return importerBaseline{err: fmt.Errorf("mutate: baseline for %s is inconclusive%s", name, stoppedBy(answer))}
	}
	// mutate-exempt: how much of the failure is shown, not whether it is.
	fmt.Fprintf(os.Stderr, "  (%s fails with nothing broken:)\n%s\n", name, tail([]byte(said.String()), 20))
	broken := failedTests(said.String())
	if len(broken) == 0 {
		broken = []string{"its test binary, which named no test"}
	}
	for i, test := range broken {
		broken[i] = name + ": " + test
	}
	return importerBaseline{broken: broken, err: errBrokenImporter}
}

// importerName is the package in dir as Importers names it, ./ and its directory from the module's
// root, and that root.
func importerName(dir string) (name, root string, err error) {
	root, err = moduleRoot(dir)
	if err != nil {
		return "", "", err
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return "", "", err
	}
	return "./" + filepath.ToSlash(rel), root, nil
}

// failedTests is the top-level tests a test binary's -test.v output says failed, in order.
func failedTests(out string) []string {
	var failed []string
	for line := range strings.SplitSeq(out, "\n") {
		if rest, ok := strings.CutPrefix(line, "--- FAIL: "); ok {
			name, _, _ := strings.Cut(rest, " ")
			failed = append(failed, name)
		}
	}
	return failed
}

// pkgRun is one package's mutations put to the tests.
type pkgRun struct {
	dir, work, timeout string
	// ceiling is timeout, which no run of tests passes; unbroken is what each is allowed a
	// multiple of.
	ceiling   time.Duration
	unbroken  *Unbroken
	slots     *Slots
	builds    *builds
	importers []string
	baselines *importerBaselines
	listed    *listings
	hints     *Hints
	results   chan<- result
	out       io.Writer
}

// run builds the package's schema and puts each mutation in it to the binary, and each it could
// not build to the tests alone, all side by side within the slots.
func (p pkgRun) run(ctx context.Context, ms []Mutation, covers *coverages) {
	var (
		s         *Schema
		schemaErr error
	)
	roomErr := building.with(ctx, func() { s, schemaErr = Schemata(ctx, p.dir, ms, filepath.Join(p.work, "schema")) })
	err := cmp.Or(roomErr, schemaErr)
	if ctx.Err() != nil {
		for _, m := range ms {
			p.results <- result{m: m, err: ctx.Err()}
		}
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "  (%s: no schema, each edit is built alone: %v)\n", p.dir, err)
		s = &Schema{Alone: ms}
	}
	_, _ = fmt.Fprintf(p.out, "  %s: %d edit(s) in one binary, %d built alone\n", p.dir, len(s.Built), len(s.Alone))
	// The package as it is says which tests reach a line: the schema moves none. Measured when
	// the first edit is asked past its hint, once, under the run's context and not that edit's.
	reaching := func(m Mutation) ([]string, error) {
		if s.Binary == "" && len(s.Alone) == 0 {
			return nil, nil
		}
		c, err := covers.of(ctx, p.dir)
		if err != nil || c == nil {
			return nil, err
		}
		return c.Reaching(m), nil
	}
	var wg sync.WaitGroup
	for _, m := range s.Built {
		wg.Go(func() {
			answer, err := p.built(ctx, m, s, reaching)
			p.results <- stopped(ctx, result{m: m, answer: answer, err: err})
		})
	}
	for i, m := range s.Alone {
		wg.Go(func() {
			// Run takes a slot for each run of tests it starts: holding one here while it waited
			// for another, for an importer, would let edits alone hold every slot and wait for ever.
			answer, err := runAlone(ctx, m, filepath.Join(p.work, "alone-"+strconv.Itoa(i)),
				Asked{Timeout: p.timeout, Unbroken: p.unbroken, Importers: m.importersOf(p.importers), slots: p.slots, baselines: p.baselines, listed: p.listed,
					hints: p.hints, reach: func() ([]string, error) { return reaching(m) }}, nil, p.out)
			p.results <- stopped(ctx, result{m: m, answer: answer, err: err})
		})
	}
	wg.Wait()
}

// stopped is r, failed with ctx's error once ctx is cancelled: what the tests did then may be the
// cancellation's doing - an importer it kept from building asks nothing, and the edit reads as
// one no test refused.
func stopped(ctx context.Context, r result) result {
	if err := ctx.Err(); err != nil {
		return result{m: r.m, err: err}
	}
	return r
}

// stoppedEarly is how a run cancelled before it asked every edit fails.
func stoppedEarly(ctx context.Context) error {
	return fmt.Errorf("mutate: stopped before every edit was asked: %w", ctx.Err())
}

// built puts m, which is in s's binary, to the test its hint names, then to the package's tests
// that reach it, then to each importer's tests, built once with the same schema: a survivor pays
// for the last.
func (p pkgRun) built(ctx context.Context, m Mutation, s *Schema, reach func(Mutation) ([]string, error)) (Answer, error) {
	if s.Binary == "" && len(p.importers) == 0 {
		return Answer{Outcome: Untested}, nil
	}
	if answer, refused := p.hinted(ctx, m, s); refused {
		return answer, nil
	}
	if s.Binary != "" {
		reaching, err := reach(m)
		if err != nil {
			return Answer{}, err
		}
		// Every test where coverage could not say which reach the edit; else those that do, in
		// groups side by side (Unbroken.packed).
		groups := [][]string{nil}
		if reaching != nil {
			groups = p.unbroken.packed(p.dir, reaching)
		}
		answer, err := first(ctx, len(groups), func(ctx context.Context, i int) (Answer, error) {
			return p.slots.ask(ctx, func(tree *Tree) (Answer, error) {
				return Ask(ctx, tree, s.Binary, p.dir, m.ID, p.unbroken.allowance(p.dir, groups[i], p.ceiling), groups[i])
			})
		})
		if err != nil || answer.Outcome != Survived {
			return answer, err
		}
	}
	return first(ctx, len(p.importers), func(ctx context.Context, i int) (Answer, error) {
		bin, dir := p.builds.importer(p.dir, p.importers[i], s.Overlay)
		if bin == "" {
			return Answer{Outcome: Survived}, nil
		}
		return p.slots.ask(ctx, func(tree *Tree) (Answer, error) {
			return p.askImporter(ctx, tree, p.importers[i], bin, dir, m.ID)
		})
	})
}

// hinted asks the test a hint names about m, which is in s's binary: alone with the edit switched
// on, and where it fails, with none. Refused only where it failed the first and passed the second;
// whatever else happened, the edit is asked as if it had no hint. An importer's test is asked in
// the importer's binary with the schema, which no baseline of the importer is run for.
func (p pkgRun) hinted(ctx context.Context, m Mutation, s *Schema) (Answer, bool) {
	h, own, ok := p.hints.of(m)
	if !ok {
		return Answer{}, false
	}
	bin, dir, importer := s.Binary, p.dir, ""
	if h.ByPackage != own {
		bin, importer = "", h.ByPackage
		if slices.Contains(m.importersOf(p.importers), importer) {
			bin, dir = p.builds.importer(p.dir, importer, s.Overlay)
		}
	}
	var took time.Duration
	answer := Answer{Outcome: Survived}
	if bin != "" {
		allowed, only := h.allowance(p.ceiling), []string{h.ByTest}
		asked, err := p.slots.ask(ctx, func(tree *Tree) (Answer, error) {
			with, err := ask(ctx, tree, "hint: run the hinted test, with the edit", bin, dir, m.ID, allowed, only)
			took += with.Took
			if err != nil || with.Outcome != Killed || with.Failure.Test != h.ByTest {
				return Answer{Outcome: Survived}, err
			}
			without, err := ask(ctx, tree, "hint: run the hinted test, without the edit", bin, dir, 0, allowed, only)
			took += without.Took
			return passedAlone(with, without, h.ByTest), err
		})
		if err == nil {
			answer = asked
		}
	}
	refused := answer.Outcome == Killed
	p.hints.tried(refused, took)
	if !refused {
		return Answer{}, false
	}
	answer.Failure, answer.hinted = Failure{Package: importer, Test: h.ByTest, Check: Confirmed}, true
	return answer, true
}

// first asks n side by side, and answers the first refusal or error once it has stopped the rest,
// whose answers then say nothing; else the first that stopped at a limit or was Flaky, which a
// refusal still to come outranks, since another's test refused the edit whatever this one's did;
// Survived where every one is. An edit its own package's tests let through was asked of its
// importers one after another, each a build and a run, and those of an edit of spin's auth server
// took 2m32s while the run's other slots stood empty.
func first(ctx context.Context, n int, ask func(ctx context.Context, i int) (Answer, error)) (Answer, error) {
	ctx, cancel := context.WithCancel(ctx)
	type asked struct {
		answer Answer
		err    error
	}
	answers := make(chan asked, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			answer, err := ask(ctx, i)
			answers <- asked{answer, err}
		})
	}
	// The rest stopped, and every process this started gone, before the answer is: a tree is
	// given back only then.
	defer func() {
		cancel()
		wg.Wait()
	}()
	held := Answer{Outcome: Survived}
	for range n {
		a := <-answers
		if a.err != nil || a.answer.Outcome == Killed {
			return a.answer, a.err
		}
		if held.Outcome == Survived {
			held = a.answer
		}
	}
	return held, nil
}

// askImporter puts edit id to the tests of the importer name, in bin, the importer's binary with the
// schema, which runs in dir; a test that fails is asked again with the edit and without (confirm).
func (p pkgRun) askImporter(ctx context.Context, tree *Tree, name, bin, dir string, id int) (Answer, error) {
	baseline := p.baselines.check(tree, dir, bin)
	if baseline.err != nil {
		return Answer{}, baseline.err
	}
	if !baseline.usable {
		return Answer{Outcome: Survived}, nil
	}
	allowed := p.baselines.unbroken.allowance(dir, nil, p.ceiling)
	answer, err := Ask(ctx, tree, bin, dir, id, allowed, nil)
	if err != nil || answer.Outcome != Killed {
		return answer, err
	}
	return confirm(ctx, answer, name, nil, func(ctx context.Context, only []string) (Answer, error) {
		return ask(ctx, tree, "schema: run an importer's test, again with the edit", bin, dir, id, allowed, only)
	}, func(ctx context.Context, only []string) (Answer, error) {
		return ask(ctx, tree, "schema: run an importer's test, without the edit", bin, dir, 0, allowed, only)
	})
}

// builds is the importers' binaries the run made, each once.
type builds struct {
	ctx  context.Context //nolint:containedctx // the run's, which every binary is built under
	work string
	mu   sync.Mutex
	bins map[string]*importerBinary
}

type importerBinary struct {
	once     sync.Once
	bin, dir string
}

// importer is importer's test binary with the schema of the package in dir, and the directory it
// runs in; an empty binary where it has no tests or would not build, which asks it nothing.
func (b *builds) importer(dir, importer, overlay string) (string, string) {
	key := dir + " " + importer
	b.mu.Lock()
	ib := b.bins[key]
	if ib == nil {
		ib = &importerBinary{}
		b.bins[key] = ib
	}
	n := len(b.bins)
	b.mu.Unlock()
	ib.once.Do(func() {
		var err error
		ib.bin, ib.dir, err = ImporterBinary(b.ctx, importer, overlay, filepath.Join(b.work, "importer-"+strconv.Itoa(n)+".test"))
		if err != nil { // mutate-exempt: what is said on stderr; an importer with no binary asks nothing either way
			fmt.Fprintf(os.Stderr, "  (%v)\n", err)
		}
	})
	return ib.bin, ib.dir
}

// runAlone builds the mutation in through an overlay under dir, and asks it as asked says, of the
// package's tests that reach it by c and then its importers'. The file itself is never
// written.
func runAlone(ctx context.Context, m Mutation, dir string, asked Asked, c *Coverage, out io.Writer) (Answer, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Answer{}, err
	}
	overlay, err := Overlay(m, dir)
	if err != nil {
		return Answer{}, err
	}
	asked.Overlay = overlay
	if c != nil {
		asked.Reaching = c.Reaching(m)
	}
	started := time.Now()
	answer, err := Run(ctx, m, asked)
	if err != nil {
		return Answer{}, err
	}
	if took := time.Since(started); took > time.Minute {
		_, _ = fmt.Fprintf(out, "  (%s took %s)\n", m, took.Round(time.Second))
	}
	return answer, nil
}

// coverages is each package's Coverage, measured once and shared by its mutations.
type coverages struct {
	mu       sync.Mutex
	by       map[string]*coverage
	timeout  string
	slots    *Slots
	unbroken *Unbroken
}

type coverage struct {
	once sync.Once
	c    *Coverage
	err  error
}

// of is dir's coverage, or nil where it could not be measured: every test is asked then.
func (cs *coverages) of(ctx context.Context, dir string) (*Coverage, error) {
	cs.mu.Lock()
	c, ok := cs.by[dir]
	if !ok {
		c = &coverage{}
		cs.by[dir] = c
	}
	cs.mu.Unlock()
	c.once.Do(func() {
		measured, err := Cover(ctx, dir, cs.timeout, cs.slots)
		var resource resourceError
		if errors.As(err, &resource) {
			c.err = fmt.Errorf("mutate: coverage baseline is inconclusive: %w", err)
			return
		}
		if err != nil { // mutate-exempt: what is said on stderr; the coverage is nil either way
			fmt.Fprintf(os.Stderr, "  (%s: no coverage, every test is asked: %v)\n", dir, err)
		}
		c.c = measured
		if measured != nil {
			cs.unbroken.recordTests(dir, measured.took)
		}
	})
	return c.c, c.err
}

// Shard is the i-th of n shares of all, from 1, for n machines to ask about one each. A
// package's edits stay in one share, since they are built into one binary and asked of one
// baseline, unless it holds more than a share: then it is dealt in pieces of a quarter of one,
// each asking its own baseline, as one machine could not build its edits that are built alone
// in its time or on its disk. Pieces are dealt largest first to the share with the fewest edits
// so far, so the shares come out about the same size, and the same all gives the same shares on
// every machine.
func Shard(all []Mutation, i, n int) []Mutation {
	type piece struct {
		pkg string
		at  int
	}
	size := map[string]int{}
	for _, m := range all {
		size[m.Package()]++
	}
	perShare := (len(all) + n - 1) / n
	quarter := max(1, perShare/4)
	of := make([]piece, len(all))
	seen := map[string]int{}
	count := map[piece]int{}
	for k, m := range all {
		p := piece{pkg: m.Package()}
		if size[p.pkg] > perShare {
			p.at = seen[p.pkg] / quarter
		}
		seen[p.pkg]++
		of[k] = p
		count[p]++
	}
	pieces := slices.SortedFunc(maps.Keys(count), func(a, b piece) int {
		return cmp.Or(count[b]-count[a], strings.Compare(a.pkg, b.pkg), a.at-b.at)
	})
	load := make([]int, n)
	share := map[piece]int{}
	for _, p := range pieces {
		least := slices.Index(load, slices.Min(load))
		share[p] = least
		load[least] += count[p]
	}
	var out []Mutation
	for k, m := range all {
		if share[of[k]] == i-1 {
			out = append(out, m)
		}
	}
	return out
}

// Spread takes mutations in rounds, one per function each time round, so a cap covers as many
// of the changed functions as it can rather than the first one exhaustively.
func Spread(all []Mutation, max int) []Mutation {
	byFunc := map[string][]Mutation{}
	var order []string
	for _, m := range all {
		key := m.File + ":" + m.Func
		if _, seen := byFunc[key]; !seen {
			order = append(order, key)
		}
		byFunc[key] = append(byFunc[key], m)
	}
	var out []Mutation
	for round := 0; len(out) < max; round++ {
		took := false
		for _, key := range order {
			if round < len(byFunc[key]) {
				out = append(out, byFunc[key][round])
				took = true
				if len(out) == max {
					return out
				}
			}
		}
		if !took {
			break
		}
	}
	return out
}
