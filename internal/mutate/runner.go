package mutate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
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
	// Refused are the mutations a test failed, which a cache can keep.
	Refused                                     []Mutation
	Killed, Unbuildable, Untested, Inconclusive int
	UntestedPackages                            map[string]bool
	// Wrote are the files the tests left, changed or removed where they ran, by their paths in
	// the source, which none of them was written to (Tree).
	Wrote []string
	// Broken are the tests that fail with nothing broken, as "<package dir>: <test>", sorted.
	Broken []string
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
func RunAll(ctx context.Context, chosen []Mutation, importers map[string][]string, timeout string, jobs int, w io.Writer) (Tally, error) {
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
	// Each slot is a tree of its own (Tree), which the process holding it runs in.
	slots := Slots(filepath.Join(work, "trees"), max(jobs, 1)) // mutate-exempt: how many run at once, not what they say
	// Serialize schema builds, which can compile many packages for one test binary.
	b := &builds{sem: make(chan struct{}, 1), work: work, bins: map[string]*importerBinary{}}
	unbroken := NewUnbroken()
	covers := &coverages{by: map[string]*coverage{}, timeout: timeout, slots: slots, unbroken: unbroken}
	byDir, dirs := byPackage(chosen)
	baselines := &importerBaselines{by: map[string]*importerBaseline{}, slots: slots, ceiling: ceiling, unbroken: unbroken}
	results := make(chan result)
	var wg sync.WaitGroup
	for i, dir := range dirs {
		wg.Go(func() {
			p := pkgRun{dir: dir, work: filepath.Join(work, strconv.Itoa(i)), timeout: timeout, ceiling: ceiling,
				unbroken: unbroken, slots: slots, builds: b, baselines: baselines, importers: importers[filepath.ToSlash(dir)], results: results, out: w}
			p.run(ctx, byDir[dir], covers)
		})
	}
	go func() { wg.Wait(); close(results) }()

	t := Tally{UntestedPackages: map[string]bool{}}
	var firstErr error
	for r := range results {
		if r.err != nil {
			firstErr = cmp.Or(firstErr, r.err)
			continue
		}
		t.count(r.m, r.answer, w)
	}
	sort.Slice(t.Survived, func(i, j int) bool { return t.Survived[i].String() < t.Survived[j].String() })
	// Every process is done, so every tree is back.
	wrote := map[string]bool{}
	for range cap(slots) {
		for _, path := range (<-slots).Wrote() {
			wrote[path] = true
		}
	}
	t.Wrote = slices.Sorted(maps.Keys(wrote))
	if len(t.Wrote) > 0 {
		_, _ = fmt.Fprintf(w, "  the tests left or changed these in their copy of the module, and not in the source: %s\n",
			strings.Join(t.Wrote, ", "))
	}
	// Every package's coverage is measured by now: each run asked for it before its first edit.
	for dir, c := range covers.by {
		if c.c != nil {
			for test := range c.c.failing {
				t.Broken = append(t.Broken, dir+": "+test)
			}
		}
	}
	for _, baseline := range baselines.by {
		t.Broken = append(t.Broken, baseline.broken...)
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
	return t, firstErr
}

// count adds what the tests did about m to t, and says it to w.
func (t *Tally) count(m Mutation, a Answer, w io.Writer) {
	switch a.Outcome {
	case Killed:
		t.Killed++
		t.Refused = append(t.Refused, m)
		_, _ = fmt.Fprintf(w, "  refused   %s\n", m)
	case Exceeded, TimedOut:
		t.Inconclusive++
		_, _ = fmt.Fprintf(w, "  INCONCLUSIVE  %s%s\n", m, stoppedBy(a))
	case Unbuildable:
		t.Unbuildable++
		_, _ = fmt.Fprintf(w, "  no edit   %s (does not build)\n", m)
	case Untested:
		t.Untested++
		t.UntestedPackages[filepath.Dir(m.File)] = true
	case Survived:
		t.Survived = append(t.Survived, m)
		_, _ = fmt.Fprintf(w, "  SURVIVED  %s\n", m)
	}
}

// stoppedBy names the stage and limit that prevented a verdict.
func stoppedBy(a Answer) string {
	switch {
	case a.Outcome == Exceeded:
		return fmt.Sprintf(" (%s stopped at %s)", a.Phase, a.Stop)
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
		dir := filepath.Dir(m.File)
		if byDir[dir] == nil {
			dirs = append(dirs, dir)
		}
		byDir[dir] = append(byDir[dir], m)
	}
	return byDir, dirs
}

// importerBaselines checks an importer on unmodified code only when a mutation reaches it.
type importerBaselines struct {
	mu       sync.Mutex
	by       map[string]*importerBaseline
	slots    chan *Tree
	ceiling  time.Duration
	unbroken *Unbroken
}

type importerBaseline struct {
	once     sync.Once
	hasTests bool
	broken   []string
	err      error
}

func (b *importerBaselines) check(ctx context.Context, pkg, dir string) (bool, error) {
	dir = absDir(dir)
	b.mu.Lock()
	base := b.by[dir]
	if base == nil {
		base = &importerBaseline{}
		b.by[dir] = base
	}
	b.mu.Unlock()
	base.once.Do(func() {
		root, err := moduleRoot(".")
		if err != nil {
			base.err = err
			return
		}
		rel, err := filepath.Rel(root, dir)
		if err != nil {
			base.err = err
			return
		}
		importer := "./" + filepath.ToSlash(rel)
		tree := <-b.slots
		defer func() { b.slots <- tree }()
		var said strings.Builder
		answer, err := runPackage(ctx, tree, pkg, dir, root, "an importer's tests, unbroken",
			nil, Allowance{Run: b.ceiling}, "", &said)
		if err != nil {
			base.err = err
			return
		}
		switch answer.Outcome {
		case Survived:
			base.hasTests = answer.Took > 0
			b.unbroken.recordWhole(dir, answer.Took, testTimes(answer.Said))
		case Exceeded, TimedOut:
			base.err = fmt.Errorf("mutate: baseline for %s is inconclusive%s", importer, stoppedBy(answer))
		case Unbuildable:
			base.err = fmt.Errorf("mutate: cannot build the baseline for %s: %s", importer, tail([]byte(said.String()), 20))
		case Killed:
			failed := failedTests(answer.Said)
			if len(failed) == 0 {
				failed = []string{"its test binary, which named no test"}
			}
			for _, test := range failed {
				base.broken = append(base.broken, importer+": "+test)
			}
			// mutate-exempt: how much of the failure is shown, not whether it is.
			fmt.Fprintf(os.Stderr, "  (%s fails with nothing broken:)\n%s\n", importer, tail([]byte(said.String()), 20))
			base.err = fmt.Errorf("mutate: importer tests fail with nothing broken: %s", strings.Join(base.broken, ", "))
		}
	})
	return base.hasTests, base.err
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
	baselines *importerBaselines
	slots     chan *Tree
	builds    *builds
	importers []string
	results   chan<- result
	out       io.Writer
}

// run builds the package's schema and puts each mutation in it to the binary, and each it could
// not build to the tests alone, all side by side within the slots.
func (p pkgRun) run(ctx context.Context, ms []Mutation, covers *coverages) {
	tree := <-p.slots
	p.builds.sem <- struct{}{}
	s, err := Schemata(ctx, p.dir, ms, filepath.Join(p.work, "schema"))
	<-p.builds.sem
	p.slots <- tree
	var stop resourceError
	if errors.As(err, &stop) {
		for _, m := range ms {
			p.results <- result{m: m, answer: Answer{Outcome: Exceeded, Phase: "schema build", Stop: stop}}
		}
		return
	}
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
	// The package as it is says which tests reach a line: the schema moves none.
	var c *Coverage
	if len(s.Built) > 0 && s.Binary != "" { // mutate-exempt: with no edit built, only one built alone reads it, and measures it itself
		var err error
		c, err = covers.of(ctx, p.dir)
		if err != nil {
			for _, m := range ms {
				p.results <- result{m: m, err: err}
			}
			return
		}
	}
	var wg sync.WaitGroup
	for _, m := range s.Built {
		wg.Go(func() {
			answer, err := p.built(ctx, m, s, c)
			p.results <- stopped(ctx, result{m: m, answer: answer, err: err})
		})
	}
	for i, m := range s.Alone {
		wg.Go(func() {
			// Measured before a slot is taken: the measuring takes slots of its own, and holding
			// one while waiting on the others is how a budget of one never finishes.
			reaching, err := covers.of(ctx, p.dir)
			if err != nil {
				p.results <- result{m: m, err: err}
				return
			}
			answer, err := runAlone(ctx, m, filepath.Join(p.work, "alone-"+strconv.Itoa(i)),
				Asked{Timeout: p.timeout, Unbroken: p.unbroken, Importers: p.importers, slots: p.slots, baselines: p.baselines}, reaching, p.out)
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

// built puts m, which is in s's binary, to the package's tests that reach it, then to each
// importer's tests, built once with the same schema: a survivor pays for the second.
func (p pkgRun) built(ctx context.Context, m Mutation, s *Schema, c *Coverage) (Answer, error) {
	if s.Binary == "" && len(p.importers) == 0 {
		return Answer{Outcome: Untested}, nil
	}
	ask := func(bin, dir string, only []string) (Answer, error) {
		tree := <-p.slots
		defer func() { p.slots <- tree }()
		return Ask(ctx, tree, bin, dir, m.ID, p.unbroken.allowance(dir, only, p.ceiling), only)
	}
	if s.Binary != "" {
		var reaching []string
		if c != nil {
			reaching = c.Reaching(m)
		}
		if reaching == nil || len(reaching) > 0 {
			if answer, err := ask(s.Binary, p.dir, reaching); err != nil || answer.Outcome != Survived {
				return answer, err
			}
		}
	}
	for _, importer := range p.importers {
		hasTests, err := p.baselines.check(ctx, importer, importer)
		if err != nil {
			return Answer{}, err
		}
		if !hasTests {
			continue
		}
		tree := <-p.slots
		bin, dir, err := p.builds.importer(ctx, p.dir, importer, s.Overlay)
		p.slots <- tree
		var stop resourceError
		if errors.As(err, &stop) {
			return Answer{Outcome: Exceeded, Phase: "schema build for " + importer, Stop: stop}, nil
		}
		if bin == "" {
			continue
		}
		if answer, err := ask(bin, dir, nil); err != nil || answer.Outcome != Survived {
			return answer, err
		}
	}
	return Answer{Outcome: Survived}, nil
}

// builds serializes schema builds and keeps each schema's importer binary.
type builds struct {
	sem  chan struct{}
	work string
	mu   sync.Mutex
	bins map[string]*importerBinary
}

type importerBinary struct {
	once     sync.Once
	bin, dir string
	err      error
	path     string
}

// importer is importer's test binary with the schema of the package in dir, and the directory it
// runs in; an empty binary where it has no tests or would not build, which asks it nothing.
func (b *builds) importer(ctx context.Context, dir, importer, overlay string) (string, string, error) {
	key := dir + " " + importer
	b.mu.Lock()
	ib := b.bins[key]
	if ib == nil {
		ib = &importerBinary{path: filepath.Join(b.work, "importer-"+strconv.Itoa(len(b.bins))+".test")}
		b.bins[key] = ib
	}
	b.mu.Unlock()
	ib.once.Do(func() {
		b.sem <- struct{}{}
		defer func() { <-b.sem }()
		ib.bin, ib.dir, ib.err = ImporterBinary(ctx, importer, overlay, ib.path)
		if ib.err != nil { // mutate-exempt: what is said on stderr; the caller gets the same error
			fmt.Fprintf(os.Stderr, "  (%v)\n", ib.err)
		}
	})
	return ib.bin, ib.dir, ib.err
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
	slots    chan *Tree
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
		var stop resourceError
		if errors.As(err, &stop) {
			c.err = err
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
