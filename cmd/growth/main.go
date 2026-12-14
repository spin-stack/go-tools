// Command growth fails when a branch leaves an area of the tree with more lines than its base has,
// unless one of the branch's commits says by how many and why, in a trailer:
//
//	Grows: cmd code 320 the CLI gets `spin logs`
//
//	growth [-base origin/main] [-areas cmd,internal/runner,internal] [-ext .go]
//	       [-tests REGEXP] [-generated REGEXP] [-summary FILE]
//
// An area is a directory -areas names, a file being in the longest one that holds it, or other;
// each is counted apart as code and as tests. The number is the most the area may grow by, and
// several trailers for one area add up. Lines are those of files with an extension -ext names,
// what -generated matches left out. The areas, the extensions and what a test is are the
// repository's, given in its Taskfile, so each repository holds its own tree to the same rule.
package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/spin-stack/go-tools/internal/interrupt"
)

func main() {
	os.Exit(run(interrupt.Context(), os.Args[1:], ".", os.Stdout, os.Stderr)) // mutate-exempt: the process's own arguments; run is what the tests drive
}

// run is the command on args in the repository at dir: 0 when no area grew past what the branch
// says, 1 when one did, 2 when it could not tell.
func run(ctx context.Context, args []string, dir string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("growth", flag.ContinueOnError)
	fs.SetOutput(stderr)
	base := fs.String("base", "origin/main", "what the branch is compared with, from where it left it")
	areas := fs.String("areas", "", "the areas, directories separated by commas; a file in none is in other")
	exts := fs.String("ext", ".go", "the extensions whose lines are counted, separated by commas")
	tests := fs.String("tests", `_test\.go$|(^|/)testdata/`, "what a path that is a test's matches")
	generated := fs.String("generated", "", "what a generated file's path matches, left out (none by default)")
	summary := fs.String("summary", "", "the job's summary file, GITHUB_STEP_SUMMARY's; none outside a workflow")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	t, err := newTree(*areas, *exts, *tests, *generated)
	if err == nil {
		err = report(ctx, t, dir, *base, *summary, stdout)
	}
	switch {
	case errors.Is(err, errGrew):
		return 1
	case err != nil:
		_, _ = fmt.Fprintf(stderr, "growth: %v\n", err)
		return 2
	}
	return 0
}

// tree is how a repository's files are counted: in which area, and whether at all.
type tree struct {
	areas     []string
	exts      []string
	tests     *regexp.Regexp
	generated *regexp.Regexp // nil leaves nothing out
}

func newTree(areas, exts, tests, generated string) (tree, error) {
	t := tree{exts: split(exts)}
	for _, a := range split(areas) {
		if a == other || strings.ContainsAny(a, " \t") || path.Clean(a) != a || path.IsAbs(a) {
			return tree{}, fmt.Errorf("-areas: %q is not a directory of the tree a trailer can name", a)
		}
		t.areas = append(t.areas, a)
	}
	var err error
	if t.tests, err = regexp.Compile(tests); err != nil {
		return tree{}, fmt.Errorf("-tests: %w", err)
	}
	if generated != "" {
		if t.generated, err = regexp.Compile(generated); err != nil {
			return tree{}, fmt.Errorf("-generated: %w", err)
		}
	}
	return t, nil
}

func split(list string) []string {
	var out []string
	for s := range strings.SplitSeq(list, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// other is the area of a file in none of the directories -areas names.
const other = "other"

type area struct{ dir, kind string }

func (a area) String() string { return a.dir + " " + a.kind }

type lines map[area]int

func (l lines) areas() []area {
	var out []area
	for a := range l {
		out = append(out, a)
	}
	slices.SortFunc(out, func(a, b area) int { return cmp.Compare(a.String(), b.String()) })
	return out
}

func (l lines) sum() int {
	n := 0
	for _, v := range l {
		n += v
	}
	return n
}

func (t tree) areaOf(file string) (area, bool) {
	if !slices.Contains(t.exts, path.Ext(file)) || (t.generated != nil && t.generated.MatchString(file)) {
		return area{}, false
	}
	a := area{dir: other, kind: "code"}
	for _, d := range t.areas {
		// The longest directory that holds the file, so internal/runner is not internal's.
		if strings.HasPrefix(file, d+"/") && (a.dir == other || len(d) > len(a.dir)) {
			a.dir = d
		}
	}
	if t.tests.MatchString(file) {
		a.kind = "tests"
	}
	return a, true
}

// netLines reads `git diff --numstat -z --no-renames`: a move inside an area is no growth, and one
// between areas is.
func (t tree) netLines(numstat string) (lines, error) {
	out := lines{}
	for rec := range strings.SplitSeq(strings.TrimSuffix(numstat, "\x00"), "\x00") {
		if rec == "" {
			continue
		}
		f := strings.SplitN(rec, "\t", 3)
		if len(f) != 3 {
			return nil, fmt.Errorf("git's numstat has a record of %d fields: %q", len(f), rec)
		}
		a, counted := t.areaOf(f[2])
		if !counted || strings.HasPrefix(rec, "-\t") {
			continue
		}
		added, err := strconv.Atoi(f[0])
		deleted, err2 := strconv.Atoi(f[1])
		if err := errors.Join(err, err2); err != nil {
			return nil, fmt.Errorf("git's numstat record %q: %w", rec, err)
		}
		out[a] += added - deleted
	}
	return out, nil
}

var trailer = regexp.MustCompile(`^(\S+) (code|tests) (\d+) \S`)

func (t tree) declared(trailers string) (lines, error) {
	out := lines{}
	for s := range strings.Lines(trailers) {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		m := trailer.FindStringSubmatch(s)
		if m == nil || (m[1] != other && !slices.Contains(t.areas, m[1])) {
			return nil, fmt.Errorf("the trailer %q is not `Grows: <area> <code|tests> <lines> <why>`, with an area of %s",
				"Grows: "+s, strings.Join(append(slices.Clone(t.areas), other), ", "))
		}
		n, err := strconv.Atoi(m[3])
		if err != nil {
			return nil, fmt.Errorf("the trailer %q: %w", "Grows: "+s, err)
		}
		out[area{m[1], m[2]}] += n
	}
	return out, nil
}

func undeclared(net, said lines) []string {
	var out []string
	for _, a := range net.areas() {
		if over := net[a] - said[a]; over > 0 {
			out = append(out, fmt.Sprintf("Grows: %s %d <why>", a, over))
		}
	}
	return out
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...) //nolint:gosec // git, with the base the caller names
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

func (t tree) diff(ctx context.Context, dir, from string) (lines, error) {
	out, err := git(ctx, dir, "diff", "--numstat", "-z", "--no-renames", from, "HEAD")
	if err != nil {
		return nil, err
	}
	return t.netLines(out)
}

var errGrew = errors.New("the branch grows areas no commit answers for")

func (t tree) measure(ctx context.Context, dir, base string) (string, error) {
	var w strings.Builder
	from, err := git(ctx, dir, "merge-base", base, "HEAD")
	if err != nil {
		return "", err
	}
	from = strings.TrimSpace(from)
	// Git knows the empty tree in every repository, so a diff from it is the whole of HEAD's.
	empty, err := git(ctx, dir, "hash-object", "-t", "tree", os.DevNull)
	if err != nil {
		return "", err
	}
	total, err := t.diff(ctx, dir, strings.TrimSpace(empty))
	if err != nil {
		return "", err
	}
	net, err := t.diff(ctx, dir, from)
	if err != nil {
		return "", err
	}
	trailers, err := git(ctx, dir, "log", "--format=%(trailers:key=Grows,valueonly,unfold)", from+"..HEAD")
	if err != nil {
		return "", err
	}
	said, err := t.declared(trailers)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&w, "growth: %d lines of %s, %+d since %s\n", total.sum(), strings.Join(t.exts, " "), net.sum(), base)
	for _, a := range net.areas() {
		if net[a] != 0 {
			fmt.Fprintf(&w, "  %s %+d\n", a, net[a])
		}
	}
	missing := undeclared(net, said)
	if len(missing) == 0 {
		return w.String(), nil
	}
	fmt.Fprintf(&w, "\nDelete as much as is added, or end a commit's message with:\n\n%s\n\n"+
		"A pushed branch can take them in its next commit, or in one made with git commit --allow-empty.\n",
		strings.Join(missing, "\n"))
	return w.String(), errGrew
}

// report writes what measure says to w, and to the job's summary file when there is one: errGrew
// once both are written, the write's error when one of them is not.
func report(ctx context.Context, t tree, dir, base, summary string, w io.Writer) error {
	said, grew := t.measure(ctx, dir, base)
	if grew != nil && !errors.Is(grew, errGrew) {
		return grew
	}
	if _, err := io.WriteString(w, said); err != nil {
		return err
	}
	if summary == "" {
		return grew
	}
	f, err := os.OpenFile(summary, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600) //nolint:gosec // the summary file the workflow names
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "```\n%s```\n", said)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return grew
}
