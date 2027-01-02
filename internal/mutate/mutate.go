// Package mutate breaks the code a change touched and asks the tests whether they notice.
//
// A test is only worth what it refuses. Eight in this tree asserted things that held however
// the code was written - a value compared with itself, a length against the constant the code
// sizes itself with, a UTF-8 check on text that was ASCII - and every one of them passed for as
// long as it existed, reporting its package covered. They were found by breaking the code and
// watching them stay green, which is the only check that reads a test by what it would refuse
// rather than by what it says.
//
// So that is the gate, pointed at the lines a change touched rather than at the tree: for each
// function the diff reaches, small edits that change what it does - a comparison inverted, a
// field no longer written, a bound moved by one - and the package's own tests run against each.
// A mutation no test refuses is either a behaviour nothing holds or an edit that means nothing;
// the first is the finding, and the second is what `mutate-exempt:` on the line is for.
//
// It does not prove a test suite good. A surviving mutation is a question, and the answer is
// either a test or a reason.
package mutate

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Mutation is one edit to one file: the bytes to put in place of the bytes that are there.
type Mutation struct {
	File  string
	Line  int
	Func  string
	What  string // what the edit does, as a person reads it
	Start int    // byte offsets into the file as it is on disk
	End   int
	With  string
	// Pkg is the directory of the package the edit is built into, where File is not one of its
	// Go files but a file it embeds, from a directory of its own maybe (PlanText); empty is
	// File's directory (Package).
	Pkg string
	// Readers are, of an edit of a file its package embeds, the importers asked about it where
	// its package's tests let it through (Readers); nil asks every importer of its package.
	Readers []string
	// Reason is the line the mutate-exempt reason over the edit starts on, where one is: only
	// Exempted plans such an edit.
	Reason int
	// ID is the mutation's number in a run, from 1, which switches it on in its package's schema
	// (Schemata). The caller numbers them.
	ID int
	// site is where the edit is built in beside the rest of its package's, and role which of the
	// site's edits it is; nil where it can only be built alone, through Overlay.
	site *site
	role role
	// reach is where the edit is, then the start of each statement around it, innermost first: a
	// test that runs the edit has been at each. Empty in a function with a goto (hasGoto), and
	// every test is asked.
	reach []place
	// text is what the edit is made in - its expression or statement, or of SQL its line - and
	// nth which of the edits alike in function, What and text it is in its file, from 0: what a
	// hint knows it by (Hints), with no line in it.
	text string
	nth  int
}

func (m Mutation) String() string {
	return fmt.Sprintf("%s:%d (%s): %s", m.File, m.Line, m.Func, m.What)
}

// Package is the directory of the package m is built into, whose tests are asked about it.
func (m Mutation) Package() string {
	return cmp.Or(m.Pkg, filepath.Dir(m.File))
}

// importersOf is the importers m is asked of where its package's tests let it through: its
// Readers where it has them, else all, its package's.
func (m Mutation) importersOf(all []string) []string {
	if m.Readers != nil {
		return m.Readers
	}
	return all
}

// Changed is the lines a diff against base touches, by file: the Go files that are not tests,
// because a mutation of a test is a question about nothing, and the files of SQL that one of
// text names (isText), each a path.Match pattern from the repository's root.
func Changed(ctx context.Context, base string, text ...string) (map[string]map[int]bool, error) {
	paths := append([]string{"*.go"}, text...)
	kept := func(path string) bool { return asked(path) || isText(path, text) }
	out, err := output("listing", exec.CommandContext(ctx, "git", append([]string{"diff", "--unified=0", "--no-color", base, "--"}, paths...)...))
	if err != nil {
		return nil, fmt.Errorf("reading the diff against %s: %w", base, err)
	}
	changed := map[string]map[int]bool{}
	file := ""
	for line := range strings.SplitSeq(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "+++ b/"):
			file = strings.TrimPrefix(line, "+++ b/")
			if !kept(file) {
				file = ""
			}
		case strings.HasPrefix(line, "@@") && file != "":
			from, count, ok := hunk(line)
			if !ok {
				continue
			}
			if changed[file] == nil {
				changed[file] = map[int]bool{}
			}
			for i := range count {
				changed[file][from+i] = true
			}
		}
	}
	// A file nothing has yet been committed of is not in a diff, and is all new code: locally
	// that is most of what a change is before it becomes a commit.
	untracked, err := output("listing", exec.CommandContext(ctx, "git", append([]string{"ls-files", "--others", "--exclude-standard", "--"}, paths...)...))
	if err != nil {
		return nil, fmt.Errorf("reading what is not committed yet: %w", err)
	}
	for path := range strings.FieldsSeq(string(untracked)) {
		if !kept(path) {
			continue
		}
		lines, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		whole := map[int]bool{}
		for i := range strings.Count(string(lines), "\n") + 1 {
			whole[i+1] = true
		}
		changed[path] = whole
	}
	return changed, nil
}

// asked is whether a changed file is one this asks the tests about: Go that is not a test, in a
// directory the go command builds. Under testdata, or a directory named with a leading . or _,
// it is a fixture go never compiles into the package - one written to fail on purpose, as
// cmd/mutate's example is. And a file this machine's build leaves out - a js/wasm program's,
// behind its constraint or its _js.go name - is one no test run here compiles: asked, its
// package is one go list does not find at all.
func asked(path string) bool {
	if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
		return false
	}
	for dir := range strings.SplitSeq(pathpkg.Dir(path), "/") {
		if dir == "testdata" || strings.HasPrefix(dir, ".") && dir != "." || strings.HasPrefix(dir, "_") {
			return false
		}
	}
	// A file that cannot be read is one a later step says so of; built, it is asked.
	built, err := build.Default.MatchFile(pathpkg.Dir(path), pathpkg.Base(path))
	return err != nil || built
}

// hunk is the range of the new file a hunk header names: @@ -old,n +new,m @@.
func hunk(header string) (int, int, bool) {
	fields := strings.Fields(header)
	if len(fields) < 3 || !strings.HasPrefix(fields[2], "+") { // mutate-exempt: git's header is four fields, `@@ -a +b @@`, so < 4 refuses nothing more
		return 0, 0, false
	}
	from, count := strings.TrimPrefix(fields[2], "+"), "1"
	if before, after, ok := strings.Cut(from, ","); ok {
		from, count = before, after
	}
	f, err := strconv.Atoi(from)
	if err != nil {
		return 0, 0, false
	}
	c, err := strconv.Atoi(count)
	if err != nil {
		return 0, 0, false
	}
	return f, c, true
}

// swaps are the operators each becomes: an edit that changes what the code decides, and not one
// that only changes how it says it.
var swaps = map[token.Token]token.Token{
	token.EQL: token.NEQ, token.NEQ: token.EQL,
	token.LSS: token.GEQ, token.GTR: token.LEQ,
	token.LEQ: token.GTR, token.GEQ: token.LSS,
	token.LAND: token.LOR, token.LOR: token.LAND,
	token.ADD: token.SUB, token.SUB: token.ADD,
}

// Plan is every mutation of the functions in one file that the changed lines reach.
func Plan(path string, changed map[int]bool) ([]Mutation, error) {
	return plan(path, changed, withoutExempt)
}

// Exempted is every edit of path that a mutate-exempt reason leaves out of Plan: the ones the
// reason says no test can tell from the code as written. A test that refuses one says the reason
// is wrong, or outlived what it was written for.
func Exempted(path string) ([]Mutation, error) {
	return plan(path, nil, onlyExempt)
}

// exempts is which edits plan makes, by whether a mutate-exempt reason covers them.
type exempts int

const (
	withoutExempt exempts = iota
	everyEdit
	onlyExempt
)

// StaleExempts is the first line of every mutate-exempt reason in path that covers no edit this
// tool would make there: one over a line it never breaks, or in a function a lane holds, or left
// behind by code that moved. A reason is an answer to an edit; with no edit it answers nothing,
// and it stays in the tree reading as if it did.
func StaleExempts(path string) ([]int, error) {
	source, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, source, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	edits, err := plan(path, nil, everyEdit)
	if err != nil {
		return nil, err
	}
	edited := map[int]bool{}
	for _, m := range edits {
		edited[m.Line] = true
	}
	var stale []int
	for _, group := range file.Comments {
		if !isExempt(group) {
			continue
		}
		// What Plan leaves alone for this reason: its own lines and the line under each.
		covers := false
		for _, c := range group.List {
			at := fset.Position(c.Pos()).Line
			covers = covers || edited[at] || edited[at+1]
		}
		if !covers {
			stale = append(stale, fset.Position(group.Pos()).Line)
		}
	}
	return stale, nil
}

// isExempt is a comment one of whose lines is a reason: it starts with the marker. Prose that
// only mentions it - this package's own - is not one.
func isExempt(group *ast.CommentGroup) bool {
	for _, c := range group.List {
		if strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(c.Text, "//")), "mutate-exempt:") {
			return true
		}
	}
	return false
}

func plan(path string, changed map[int]bool, which exempts) ([]Mutation, error) {
	source, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, source, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// Generated code is its generator's: a change to it is a change to a query or a schema,
	// whose own tests are where it is asked about, and an edit here is one nothing may make.
	if ast.IsGenerated(file) {
		return nil, nil
	}
	exempt := map[int]int{}
	if which != everyEdit {
		exempt = exemptLines(fset, file)
	}
	line := func(n ast.Node) int { return fset.Position(n.Pos()).Line }

	var out []Mutation
	add := func(name string, m edit, reach []place) {
		at := line(m.node)
		reason := cmp.Or(exempt[at], exempt[at-1])
		if (reason != 0) != (which == onlyExempt) {
			return
		}
		out = append(out, Mutation{
			File: path, Line: at, Func: name, What: m.what, Reason: reason,
			Start: fset.Position(m.node.Pos()).Offset, End: fset.Position(m.node.End()).Offset, With: m.with,
			site: m.site, role: m.role, reach: reach, text: textOf(source, fset, m),
		})
	}

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || !touches(fset, fn, changed) {
			continue
		}
		name := fn.Name.Name
		held, err := heldByLane(path, fn)
		if err != nil {
			return nil, err
		}
		if held {
			continue
		}
		sizes, logged := meaningless(fn.Body)
		jumps := hasGoto(fn.Body)
		var around []ast.Node
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if n == nil {
				around = around[:len(around)-1]
				return true
			}
			around = append(around, n)
			for _, m := range edits(n, source, fset) {
				if sizes[m.node] || within(m.node, logged) {
					continue
				}
				var reach []place
				if !jumps {
					reach = reachOf(fset, m.node, around)
				}
				add(name, m, reach)
			}
			return true
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Line < out[j].Line })
	number(out)
	return out, nil
}

// textOf is the source an edit is made in: the whole of the node its site rewrites, so a swapped
// operator is known by the expression it is in, and else what the edit replaces.
func textOf(source []byte, fset *token.FileSet, m edit) string {
	if m.site != nil {
		return string(source[m.site.start:m.site.end])
	}
	return string(source[fset.Position(m.node.Pos()).Offset:fset.Position(m.node.End()).Offset])
}

// number gives each of ms, the edits of one file, its nth: its place, in the order of the file
// and whatever order ms is in, among those of the same function, What and text.
func number(ms []Mutation) {
	order := make([]int, len(ms))
	for i := range ms {
		order[i] = i
	}
	// Two edits alike are of two nodes with the same text, and no two of those start together.
	sort.SliceStable(order, func(i, j int) bool { return ms[order[i]].Start < ms[order[j]].Start })
	seen := map[[3]string]int{}
	for _, i := range order {
		alike := [3]string{ms[i].Func, ms[i].What, ms[i].text}
		ms[i].nth = seen[alike]
		seen[alike]++
	}
}

// reachOf is where a test that runs node has been: node, then the start of each statement of
// around, the nodes from the function's body down to node, innermost first.
func reachOf(fset *token.FileSet, node ast.Node, around []ast.Node) []place {
	reach := []place{placeOf(fset, node.Pos())}
	for _, n := range slices.Backward(around) {
		if s, ok := n.(ast.Stmt); ok {
			reach = append(reach, placeOf(fset, s.Pos()))
		}
	}
	return reach
}

// hasGoto is whether body jumps with a goto. Coverage counts a labeled for, switch or select in
// the block it ends, whose counter a goto to the label skips: the test that jumped reads as one
// that never reached the statement, and nobody knows who reaches an edit in such a function.
func hasGoto(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if b, ok := n.(*ast.BranchStmt); ok && b.Tok == token.GOTO {
			found = true
		}
		return !found
	})
	return found
}

// meaningless is what, in one function, an edit would change nothing a caller could observe by:
// literals that only size something, and the conditions of branches that only log. Each was
// answered line by line with a mutate-exempt saying so - a fifth of every one in the tree - so
// they are not made at all.
func meaningless(body *ast.BlockStmt) (map[ast.Node]bool, []ast.Expr) {
	sizes := map[ast.Node]bool{}
	var logged []ast.Expr
	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			if id, ok := node.Fun.(*ast.Ident); !ok || id.Name != "make" || len(node.Args) < 2 {
				return true
			}
			switch node.Args[0].(type) {
			case *ast.MapType:
				// A size hint: the map holds what it is given either way.
				sizes[node.Args[1]] = true
			case *ast.ArrayType:
				// A slice's capacity. Its length is what it holds, and is still broken.
				if len(node.Args) == 3 {
					sizes[node.Args[2]] = true
				}
			case *ast.ChanType:
				// A buffer already asynchronous, grown by one. Zero to one is another channel -
				// a send that blocked returns - and is still made.
				if lit, ok := node.Args[1].(*ast.BasicLit); ok && lit.Value != "0" {
					sizes[lit] = true
				}
			}
		case *ast.BinaryExpr:
			// A duration's count: how long a timeout is, which no test holds without waiting it out.
			if node.Op == token.MUL {
				if timeUnit(node.Y) {
					sizes[node.X] = true
				}
				if timeUnit(node.X) {
					sizes[node.Y] = true
				}
			}
		case *ast.IfStmt:
			if node.Else == nil && onlyLogs(node.Body) {
				logged = append(logged, node.Cond)
			}
		}
		besideFailures(n, sizes)
		return true
	})
	return sizes, logged
}

// besideFailures marks the literals returned beside an error that is never nil: return 0, err
// under `if err != nil`, or beside a new error or a sentinel. Nobody reads them.
func besideFailures(n ast.Node, sizes map[ast.Node]bool) {
	switch node := n.(type) {
	case *ast.IfStmt:
		if checked := nonNil(node.Cond); checked != "" {
			for _, stmt := range node.Body.List {
				if ret, ok := stmt.(*ast.ReturnStmt); ok && failing(ret, checked) {
					unread(ret, sizes)
				}
			}
		}
	case *ast.ReturnStmt:
		if failing(node, "") {
			unread(node, sizes)
		}
	}
}

// nonNil is the name cond asks is not nil, as in `err != nil`; empty for any other condition.
func nonNil(cond ast.Expr) string {
	b, ok := cond.(*ast.BinaryExpr)
	if !ok || b.Op != token.NEQ {
		return ""
	}
	x, okX := b.X.(*ast.Ident)
	y, okY := b.Y.(*ast.Ident)
	if !okX || !okY || y.Name != "nil" {
		return ""
	}
	return x.Name
}

// failing says ret returns an error that is never nil: a new one (errors.New, fmt.Errorf,
// connect.NewError), a sentinel (ErrSomething), or checked, the name its if found not nil.
func failing(ret *ast.ReturnStmt, checked string) bool {
	if len(ret.Results) < 2 {
		return false
	}
	switch last := ret.Results[len(ret.Results)-1].(type) {
	case *ast.Ident:
		return last.Name == checked && checked != "" || sentinel.MatchString(last.Name)
	case *ast.SelectorExpr:
		return sentinel.MatchString(last.Sel.Name)
	case *ast.CallExpr:
		sel, ok := last.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		pkg, ok := sel.X.(*ast.Ident)
		return ok && (pkg.Name == "errors" && sel.Sel.Name == "New" ||
			pkg.Name == "fmt" && sel.Sel.Name == "Errorf" ||
			pkg.Name == "connect" && sel.Sel.Name == "NewError")
	}
	return false
}

// sentinel is a sentinel error's name, exported or not: ErrGone, errNoStore - never err itself,
// which may be nil.
var sentinel = regexp.MustCompile(`^[Ee]rr[A-Z]`)

// unread marks the literals ret returns beside its error as nothing a caller reads.
func unread(ret *ast.ReturnStmt, sizes map[ast.Node]bool) {
	for _, r := range ret.Results[:len(ret.Results)-1] {
		if lit, ok := r.(*ast.BasicLit); ok {
			sizes[lit] = true
		}
	}
}

func within(n ast.Node, spans []ast.Expr) bool {
	for _, s := range spans {
		if n.Pos() >= s.Pos() && n.End() <= s.End() {
			return true
		}
	}
	return false
}

func timeUnit(e ast.Expr) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || pkg.Name != "time" {
		return false
	}
	switch sel.Sel.Name {
	case "Nanosecond", "Microsecond", "Millisecond", "Second", "Minute", "Hour":
		return true
	}
	return false
}

// onlyLogs is a block of nothing but log lines, in this tree's idiom: log.G(ctx) or log.L, or
// a logger, then With* fields, then the level. Anything else in it - a return, an assignment -
// and the branch does something a test can see.
func onlyLogs(block *ast.BlockStmt) bool {
	if len(block.List) == 0 {
		return false
	}
	for _, stmt := range block.List {
		expr, ok := stmt.(*ast.ExprStmt)
		if !ok {
			return false
		}
		call, ok := expr.X.(*ast.CallExpr)
		if !ok || !logCall(call) {
			return false
		}
	}
	return true
}

func logCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	switch sel.Sel.Name {
	case "Trace", "Debug", "Info", "Warn", "Error":
	default:
		return false
	}
	// Down the chain to what it starts from: log (the package) or a logger.
	for x := sel.X; ; {
		switch v := x.(type) {
		case *ast.CallExpr:
			x = v.Fun
		case *ast.SelectorExpr:
			x = v.X
		case *ast.Ident:
			return v.Name == "log" || v.Name == "logger"
		default:
			return false
		}
	}
}

// edit is one mutation of one node, before it is given the function it is in.
type edit struct {
	node ast.Node
	what string
	with string
	site *site
	role role
}

// edits are the ways one node can be made to decide something else.
func edits(n ast.Node, source []byte, fset *token.FileSet) []edit {
	switch node := n.(type) {
	case *ast.BinaryExpr:
		if to, ok := swaps[node.Op]; ok {
			return []edit{{opPos{node.OpPos, node.Op}, fmt.Sprintf("%s becomes %s", node.Op, to), to.String(),
				binarySite(node, fset), roleSwap}}
		}
	case *ast.ReturnStmt:
		var out []edit
		for _, r := range node.Results {
			if b, ok := r.(*ast.BinaryExpr); ok && swaps[b.Op] != 0 {
				// A comparison's left side is not what it returns but for a bool compared with
				// another, and a schema cannot say which: that one is built alone.
				s := binarySite(b, fset)
				if s.kind == siteFlip {
					s = nil
				}
				out = append(out, edit{b, "the result is its left side alone", exprText(source, fset, b.X), s, roleLeft})
			}
		}
		return out
	case *ast.AssignStmt:
		// A field a function writes is the mark it leaves: p.last = now, and the tests that
		// never noticed it was gone.
		if len(node.Lhs) == 1 && len(node.Rhs) == 1 && node.Tok == token.ASSIGN {
			if _, ok := node.Lhs[0].(*ast.SelectorExpr); ok {
				return []edit{{node, "the field is not written", "_ = " + exprText(source, fset, node.Rhs[0]),
					pairSite(siteSet, node, node.Lhs[0], node.Rhs[0], fset), roleOnly}}
			}
		}
	case *ast.BasicLit:
		if node.Kind == token.INT {
			if v, err := strconv.Atoi(node.Value); err == nil {
				return []edit{{node, fmt.Sprintf("%d becomes %d", v, v+1), strconv.Itoa(v + 1),
					pairSite(siteLit, node, node, node, fset), roleOnly}}
			}
		}
	}
	return nil
}

// opPos is the operator's own position, as a node, so an edit replaces the operator alone
// rather than the expression around it.
type opPos struct {
	pos token.Pos
	op  token.Token
}

func (o opPos) Pos() token.Pos { return o.pos }
func (o opPos) End() token.Pos { return o.pos + token.Pos(len(o.op.String())) }

// placeOf is p where the file has it, not where a //line directive says: what cover names.
func placeOf(fset *token.FileSet, p token.Pos) place {
	at := fset.PositionFor(p, false)
	return place{at.Line, at.Column}
}

func exprText(source []byte, fset *token.FileSet, e ast.Expr) string {
	return string(source[fset.Position(e.Pos()).Offset:fset.Position(e.End()).Offset])
}

func touches(fset *token.FileSet, fn *ast.FuncDecl, changed map[int]bool) bool {
	// No lines is every line: the whole file, which is what StaleExempts plans.
	if changed == nil {
		return true
	}
	from, to := fset.Position(fn.Pos()).Line, fset.Position(fn.End()).Line
	for line := from; line <= to; line++ {
		if changed[line] {
			return true
		}
	}
	return false
}

// laneMarker, in a function's doc comment, says what holds the function is a lane this run
// cannot be: a test that needs root and KVM, as launching a machine does, followed by the name
// of that test. The whole function is left out, and the test must exist - among the files of
// any build tag - or the plan fails: a marker naming nothing is an exemption with no answer
// behind it. The test is in the function's package, or named with the package's directory from
// the module's root, internal/e2e.TestName: what wires a binary together is held by the lane
// that runs the binary, and nothing in its own package starts one.
const laneMarker = "mutate-lane:"

// heldByLane reports whether fn is marked as held by a lane's test, and checks that the test
// it names is there.
func heldByLane(path string, fn *ast.FuncDecl) (bool, error) {
	if fn.Doc == nil {
		return false, nil
	}
	_, rest, ok := strings.Cut(fn.Doc.Text(), laneMarker)
	if !ok {
		return false, nil
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return false, fmt.Errorf("%s: %s names no test after %q", path, fn.Name.Name, laneMarker)
	}
	test, dir := strings.TrimRight(fields[0], ".,;:"), filepath.Dir(path)
	if strings.Contains(test, "/") {
		// The test's name is the extension of the path's last element: e2e.TestName.
		name := pathpkg.Ext(test)
		root, err := moduleRoot(dir)
		if err != nil {
			return false, fmt.Errorf("%s: %s: %w", path, fn.Name.Name, err)
		}
		test, dir = strings.TrimPrefix(name, "."), filepath.Join(root, filepath.FromSlash(strings.TrimSuffix(test, name)))
	}
	if !strings.HasPrefix(test, "Test") {
		return false, fmt.Errorf("%s: %s names no test after %q", path, fn.Name.Name, laneMarker)
	}
	tests, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		return false, err
	}
	for _, f := range tests {
		b, err := os.ReadFile(f)
		if err != nil {
			return false, err
		}
		if strings.Contains(string(b), "func "+test+"(") {
			return true, nil
		}
	}
	return false, fmt.Errorf("%s: %s is marked as held by %s, and no test in %s is called that", path, fn.Name.Name, test, dir)
}

// LaneFunctions is the first and last line of each function in the file at path that a lane's
// test holds, as mutate reads laneMarker: coverfloor leaves these out of a coverage floor for the
// reason mutate makes no edit in them, and asks here so the two cannot drift.
func LaneFunctions(path string) ([][2]int, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("parsing %s for %s: %w", path, laneMarker, err)
	}
	var lanes [][2]int
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		held, err := heldByLane(path, fn)
		if err != nil {
			return nil, err
		}
		if held {
			lanes = append(lanes, [2]int{fset.Position(fn.Pos()).Line, fset.Position(fn.End()).Line})
		}
	}
	return lanes, nil
}

// moduleRoot is the directory above dir that holds go.mod.
func moduleRoot(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for d := abs; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d, nil
		}
		if filepath.Dir(d) == d {
			return "", fmt.Errorf("no go.mod above %s", dir)
		}
	}
}

// exemptLines are the lines a mutate-exempt comment is written on, each to the line its reason
// starts on, which tells one reason from another. The line under it is covered
// by its caller, which asks about the line it is on and the one above - so covering it here too
// would be a second answer to the same question, and one no test could tell from the first.
func exemptLines(fset *token.FileSet, file *ast.File) map[int]int {
	out := map[int]int{}
	for _, group := range file.Comments {
		if !isExempt(group) {
			continue
		}
		for _, c := range group.List {
			out[fset.Position(c.Pos()).Line] = fset.Position(group.Pos()).Line
		}
	}
	return out
}

// Overlay writes the file with this mutation in it under dir, never over the file itself, and
// gives back the overlay that has `go` build it in the file's place (go help build, -overlay).
// The tree is not touched, so mutations run side by side and the checkout stays usable while
// they do: editing in place, a run that was stopped left a mutation in the source.
func Overlay(m Mutation, dir string) (string, error) {
	source, err := os.ReadFile(m.File)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(m.File)
	if err != nil {
		return "", err
	}
	mutated := filepath.Join(dir, filepath.Base(m.File))
	if err := os.WriteFile(mutated, append(append(bytes.Clone(source[:m.Start]), m.With...), source[m.End:]...), 0o600); err != nil {
		return "", err
	}
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {abs: mutated}})
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "overlay.json")
	return path, os.WriteFile(path, overlay, 0o600)
}

// Outcome is what the tests did about one mutation.
type Outcome int

const (
	// Killed: a test refused the mutated code, which is the answer this gate wants.
	Killed Outcome = iota
	// Survived: every test passed with the behaviour changed.
	Survived
	// Unbuildable: the edit does not compile, so it asks nothing.
	Unbuildable
	// Untested: the package has no tests at all, so there was nobody to ask.
	Untested
	// Exceeded: a build or a run stopped at a resource limit.
	Exceeded
	// TimedOut: a test or a run stopped at its time allowance.
	TimedOut
	// Flaky: the only test that failed with the edit in failed for something else (confirm). It
	// refuses nothing, and lets nothing through.
	Flaky
)

// Failure is the test that failed with an edit in: Test, of the edit's own package's tests or, where
// Package names one, of that importer's, as Importers names it (./ and its directory from the
// module's root). Test is empty where the test binary failed and named none.
type Failure struct {
	Package, Test string
	// Check is what asking it again said; zero where it was asked once.
	Check Check
}

func (f Failure) String() string {
	test := cmp.Or(f.Test, "its test binary, which named no test")
	if f.Package == "" {
		return test
	}
	return f.Package + ": " + test
}

// Check is what a test that failed with an edit in said asked again (confirm).
type Check int

const (
	// Confirmed: it failed again with the edit in, and passed without it.
	Confirmed Check = iota + 1
	// PassedAgain: it passed when asked again with the edit in.
	PassedAgain
	// FailsWithout: it failed again with the edit in, and without it too.
	FailsWithout
)

// Answer is what the tests asked about one mutation did, and said.
type Answer struct {
	Outcome Outcome
	Said    string
	// Failure is, of a Killed or a Flaky, the test that failed with the edit in.
	Failure Failure
	// RanPast is, of a TimedOut, the test stopped, empty where it was the run; Allowed is what it
	// ran past.
	RanPast string
	Allowed time.Duration
	// Resource tells which limit stopped a build or a run.
	Resource resourceError
	// Took is how long the tests ran.
	Took time.Duration
	// hinted is, of a Killed, that the test a hint named refused the edit, and alone how long
	// the test that refused it ran in a process of its own without the edit, where one did.
	hinted bool
	alone  time.Duration
}

// testArgs are a test binary's flags: every test, or only those named. No timeout of the binary's
// own: the run's allowance stops it, with every process it started (askBinary).
func testArgs(only []string) []string {
	args := []string{"-test.count=1", "-test.failfast", "-test.v", "-test.timeout=0"}
	if only == nil {
		return args
	}
	return append(args, "-test.run", "^("+strings.Join(only, "|")+")$")
}

// askBinary runs the test binary bin in the tree's copy of pkgDir, with env, and stops it and
// every process it started once it, or a test in it, runs past what it is allowed.
func askBinary(ctx context.Context, tree *Tree, what, bin, pkgDir string, env, only []string, a Allowance) (Answer, error) {
	var (
		out      []byte
		resource resourceError
		runErr   error
		took     time.Duration
		pace     *pacer
		ranOut   bool
	)
	// The allowance is the binary's from its start, not the copying of the module into a tree
	// used for the first time.
	if err := tree.in(ctx, pkgDir, func(at, tmp string) {
		// Cancellable with no bound too: the pacer stops a test past its own allowance through it.
		var (
			limited context.Context
			cancel  context.CancelFunc
		)
		if a.Run > 0 { // mutate-exempt: a run of a nanosecond is one nobody allows; 0 is no bound
			limited, cancel = context.WithTimeout(ctx, a.Run)
		} else {
			limited, cancel = context.WithCancel(ctx)
		}
		defer cancel()
		pace = &pacer{each: a.Each, stop: cancel}
		cmd := exec.CommandContext(limited, bin, testArgs(only)...) //nolint:gosec // a test binary this run built
		cmd.Dir, cmd.Env = at, slices.Concat(env, []string{"TMPDIR=" + tmp})
		started := time.Now()
		out, resource, runErr = bounded(what, cmd, pace)
		took = time.Since(started)
		ranOut = limited.Err() != nil
	}); err != nil {
		return Answer{}, err
	}
	answer := Answer{Said: string(out), Took: took}
	// A test binary the cancellation killed failed, and would read as the edit refused.
	if err := ctx.Err(); err != nil {
		return answer, err
	}
	test, ranPast := pace.stopped()
	switch {
	case resource != "":
		answer.Outcome, answer.Resource = Exceeded, resource
	case runErr == nil:
		answer.Outcome = Survived
	case test != "":
		answer.Outcome, answer.RanPast, answer.Allowed = TimedOut, test, ranPast
	case ranOut:
		answer.Outcome, answer.Allowed = TimedOut, a.Run
	default:
		// Killed, the zero Outcome: a test that fails is the edit refused, not this run failing.
		answer.Failure.Test = failedTest(answer.Said, only)
	}
	return answer, nil
}

// failedTest is the test a test binary's -test.v output says stopped it: the last top-level test it
// says failed, of only where the run named its tests, else the one it started last and never ended
// - one that exited the process, or whose goroutine panicked. Empty where it names neither: a
// TestMain that failed. Not the first: a test that runs another test binary prints its -test.v,
// whose failures come before the test's own end, and -test.failfast starts no test after that end.
func failedTest(out string, only []string) string {
	failed := failedTests(out)
	if only != nil {
		failed = slices.DeleteFunc(failed, func(test string) bool { return !slices.Contains(only, test) })
	}
	if len(failed) > 0 {
		return failed[len(failed)-1]
	}
	running := ""
	for line := range strings.SplitSeq(out, "\n") {
		if test := framed(testStart, line, false); test != "" {
			running = test
		} else if test := framed(testOver, line, true); test == running {
			running = ""
		}
	}
	return running
}

// confirm is a, the answer of a test of pkg's (Failure) that failed with the edit in, once that
// test is asked again: alone - or what was asked, where it named none - with the edit in, and then
// without it. Killed only where it fails with the edit both times and passes without it; otherwise
// Flaky. A test that passes with the edit in, or fails without it, failed for something the edit
// did not do: an importer's tests are asked whole beside every other edit's, under load, of a
// baseline run once, and one in five of the refusals a sweep of spin's reported was such a
// failure (#237). A name the binary has no test of - read off another binary's -test.v, which a
// test that runs one printed after its own failure - runs nothing and passes: what was asked is
// asked instead, and names the test.
func confirm(ctx context.Context, a Answer, pkg string, asked []string, again, without func(context.Context, []string) (Answer, error)) (Answer, error) {
	a.Failure.Package = pkg
	only := asked
	if a.Failure.Test != "" {
		only = []string{a.Failure.Test}
	}
	a.Outcome, a.Failure.Check = Flaky, PassedAgain
	re, err := again(ctx, only)
	if err != nil {
		return Answer{}, err
	}
	if _, ran := testTimes(re.Said)[a.Failure.Test]; re.Outcome == Survived && !ran && a.Failure.Test != "" {
		only = asked
		if re, err = again(ctx, only); err != nil {
			return Answer{}, err
		}
		a.Failure.Test = re.Failure.Test
	}
	a.Said += re.Said
	if re.Outcome == Survived {
		return a, nil
	}
	clean, err := without(ctx, only)
	if err != nil {
		return Answer{}, err
	}
	a.Said += clean.Said
	if clean.Outcome != Survived {
		a.Failure.Check = FailsWithout
		return a, nil
	}
	a.Outcome, a.Failure.Check = Killed, Confirmed
	if len(only) == 1 {
		a.alone = clean.Took
	}
	return a, nil
}

// Asked is how one mutation is put to the tests.
type Asked struct {
	// Overlay is the file Overlay made, which has the mutation built in the file's place; empty
	// asks about the file as it is.
	Overlay string
	// Timeout is what no run of tests may pass, as -timeout says it.
	Timeout string
	// Unbroken is how long the tests took with nothing broken, of which each run is allowed a
	// multiple; nil is not known, and each is allowed Timeout.
	Unbroken *Unbroken
	// Reaching are the package's own tests that execute the edit (Coverage.Reaching), and only
	// those are run: a test that never reaches the edit cannot refuse it. Nil is not known, and
	// every test is run; empty is none, and the package's tests are not run.
	Reaching []string
	// Importers are the packages asked when the package's own tests let the edit through.
	Importers []string
	// Tree is where the tests run, the caller's to hold for the call; nil is one of the call's
	// own. Never the package's own directory (Tree says why). Unused where slots is set.
	Tree *Tree

	// slots is the run's test processes, one taken for each run of tests this starts.
	slots     *Slots
	baselines *importerBaselines
	listed    *listings
	// hints are who refused the edit before, asked first (Hints); reach is Reaching, asked for
	// only once the edit builds and its hint did not refuse it, so that a package whose edits
	// hints refuse is not measured.
	hints *Hints
	reach func() ([]string, error)
}

// Run builds the tests of the package the mutated file belongs to where its sources are, and runs
// them in the tree, stopping at the first that fails.
//
// An edit its own package's tests let through is asked of the packages that import that one
// directly, when importers names any: a package's behaviour is often held by its caller's tests -
// the QMP client's file passing by the chain manager's - and counting those as survivors made the
// gate report tests that exist as missing. Only a survivor pays for the second run.
//
// The binaries are built with go test -c and run here rather than by go test, which runs each in
// its package's directory, where every edit asked at once would read what the others wrote.
func Run(ctx context.Context, m Mutation, a Asked) (Answer, error) {
	ceiling, err := time.ParseDuration(a.Timeout)
	if err != nil {
		return Answer{}, fmt.Errorf("mutate: the timeout %q: %w", a.Timeout, err)
	}
	dir := m.Package()
	tests := hasTests(ctx, a.listed, dir)
	if !tests && len(a.Importers) == 0 {
		return Answer{Outcome: Untested}, nil
	}
	if unbuildable, err := a.unbuildable(ctx, dir); err != nil || unbuildable {
		return Answer{Outcome: Unbuildable}, err
	}
	slots, done, err := a.slotsFor()
	if err != nil {
		return Answer{}, err
	}
	defer done()
	if answer, refused := a.hinted(ctx, m, slots, ceiling); refused {
		return answer, nil
	}
	if a.reach != nil {
		if a.Reaching, err = a.reach(); err != nil {
			return Answer{}, err
		}
	}
	var runs []testRun
	if tests && (a.Reaching == nil || len(a.Reaching) > 0) {
		runs = append(runs, testRun{dir: dir, pkgs: []string{"."}, only: a.Reaching, what: "the package's tests"})
	}
	if len(a.Importers) > 0 {
		runs = append(runs, testRun{pkgs: a.Importers, what: "the importers' tests", baselines: a.baselines})
	}
	// What each run of tests said, in the order each ended.
	var (
		mu   sync.Mutex
		said strings.Builder
	)
	saying := func() string {
		mu.Lock()
		defer mu.Unlock()
		return said.String()
	}
	for _, set := range runs {
		listed, err := a.listed.list(ctx, set.dir, append([]string{"-f", "{{.ImportPath}} {{.Dir}}"}, set.pkgs...)...)
		if err != nil {
			return Answer{Said: saying()}, fmt.Errorf("mutate: listing %s: %w", strings.Join(set.pkgs, " "), err)
		}
		lines := strings.Split(strings.TrimSpace(string(listed)), "\n")
		// The importers side by side (first), each in a tree of its own.
		answer, err := first(ctx, len(lines), func(ctx context.Context, i int) (Answer, error) {
			return slots.ask(ctx, func(tree *Tree) (Answer, error) {
				path, pkgDir, _ := strings.Cut(lines[i], " ")
				var own strings.Builder
				answer, err := a.askPackage(ctx, tree, set, path, pkgDir, ceiling, &own)
				mu.Lock()
				said.WriteString(own.String())
				mu.Unlock()
				return answer, err
			})
		})
		if err != nil || answer.Outcome != Survived {
			answer.Said = saying()
			return answer, err
		}
	}
	return Answer{Outcome: Survived, Said: saying()}, nil
}

// hinted asks the test a hint names about m, which a's overlay builds in: alone with the edit, in
// a build of its own as every edit built alone is asked, and where it fails, without the edit in
// another. Refused only where it failed the first and passed the second; whatever else happened,
// the edit is asked as if it had no hint.
func (a Asked) hinted(ctx context.Context, m Mutation, slots *Slots, ceiling time.Duration) (Answer, bool) {
	h, own, ok := a.hints.of(m)
	if !ok || a.Overlay == "" {
		return Answer{}, false
	}
	set, importer := testRun{dir: m.Package(), pkgs: []string{"."}}, ""
	if h.ByPackage != own {
		set, importer = testRun{pkgs: []string{h.ByPackage}}, h.ByPackage
	}
	var took time.Duration
	answer := Answer{Outcome: Survived}
	if importer == "" || slices.Contains(a.Importers, importer) {
		answer = func() Answer {
			listed, err := a.listed.list(ctx, set.dir, append([]string{"-f", "{{.ImportPath}} {{.Dir}}"}, set.pkgs...)...)
			if err != nil {
				return Answer{Outcome: Survived}
			}
			path, pkgDir, _ := strings.Cut(strings.TrimSpace(string(listed)), " ")
			allowed, only := h.allowance(ceiling), []string{h.ByTest}
			answer, err := slots.ask(ctx, func(tree *Tree) (Answer, error) {
				var said strings.Builder
				ask := func(what, overlay string) (Answer, error) {
					bin, err := tree.bin()
					if err != nil {
						return Answer{}, err
					}
					answer, err := runPackage(ctx, tree, bin, path, pkgDir, set.dir, what, only, allowed, overlay, &said)
					took += answer.Took
					return answer, err
				}
				return askHinted(h.ByTest, func(edit bool) (Answer, error) {
					if edit {
						return ask("a hinted test, with the edit", a.Overlay)
					}
					return ask("a hinted test, without the edit", "")
				})
			})
			if err != nil {
				return Answer{Outcome: Survived}
			}
			return answer
		}()
	}
	refused := answer.Outcome == Killed
	a.hints.tried(refused, took)
	if !refused {
		return Answer{}, false
	}
	answer.Failure, answer.hinted = Failure{Package: importer, Test: h.ByTest, Check: Confirmed}, true
	return answer, true
}

// askHinted is what test, the one a hint names, says of an edit: asked alone with the edit in
// and, only where it is the test that failed then, without. Killed where it ran without and
// passed; Survived, which sends the edit on to be asked as any other, whatever else happened - it
// passed, ran out of its time, failed once and not again, is a test no longer, or fails whatever
// the edit. A test that did not refuse is not run a second time.
func askHinted(test string, ask func(edit bool) (Answer, error)) (Answer, error) {
	with, err := ask(true)
	if err != nil || with.Outcome != Killed || with.Failure.Test != test {
		return Answer{Outcome: Survived}, err
	}
	without, err := ask(false)
	if _, ran := testTimes(without.Said)[test]; !ran || without.Outcome != Survived {
		return Answer{Outcome: Survived}, err
	}
	with.alone = without.Took
	return with, err
}

// testRun is one set of packages Run asks: the package's own tests, named from its directory, or
// its importers', from the module's root, from where this runs.
type testRun struct {
	dir       string
	pkgs      []string
	only      []string
	what      string // what its processes are counted under
	baselines *importerBaselines
}

// askPackage builds the tests of the package of set at path, which run in pkgDir, with the edit a
// asks about, and runs them in the tree, writing what they said to said. An importer's are asked
// once its tests pass with nothing broken, and a test of its that fails is asked again (confirm):
// in the binary that failed, and without the edit in a build of its own.
func (a Asked) askPackage(ctx context.Context, tree *Tree, set testRun, path, pkgDir string, ceiling time.Duration, said *strings.Builder) (Answer, error) {
	unbroken, importer := a.Unbroken, ""
	if set.baselines != nil {
		baseline := set.baselines.check(tree, pkgDir, "")
		if baseline.err != nil {
			return Answer{}, baseline.err
		}
		if !baseline.usable {
			return Answer{Outcome: Survived}, nil
		}
		var err error
		if importer, _, err = importerName(pkgDir); err != nil {
			return Answer{}, err
		}
		unbroken = set.baselines.unbroken
	}
	bin, err := tree.bin()
	if err != nil {
		return Answer{}, err
	}
	allowed := unbroken.allowance(pkgDir, set.only, ceiling)
	answer, err := runPackage(ctx, tree, bin, path, pkgDir, set.dir, set.what, set.only, allowed, a.Overlay, said)
	if err != nil || answer.Outcome != Killed || importer == "" {
		return answer, err
	}
	return confirm(ctx, answer, importer, set.only, func(ctx context.Context, only []string) (Answer, error) {
		return runBuilt(ctx, tree, bin, path, pkgDir, "an importer's test, again with the edit", only, allowed, said)
	}, func(ctx context.Context, only []string) (Answer, error) {
		unbroken, err := tree.bin()
		if err != nil {
			return Answer{}, err
		}
		return runPackage(ctx, tree, unbroken, path, pkgDir, set.dir, "an importer's test, without the edit", only, allowed, "", said)
	})
}

// unbuildable is whether the edit a asks about does not build in the package in dir; never where a
// asks about the file as it is. Answered before any test is: asked of the importers first, each ran
// with nothing broken before the edit was built into it, and an edit of spin's auth server that no
// test of its own reaches took 5m24s to say it did not build (49006311862).
func (a Asked) unbuildable(ctx context.Context, dir string) (bool, error) {
	if a.Overlay == "" {
		return false, nil
	}
	builds, err := buildsWith(ctx, dir, a.Overlay)
	return !builds, err
}

// slotsFor is where a's runs of tests take their trees: the run's, else one tree alone - a's, or
// one of its own in a directory done removes.
func (a Asked) slotsFor() (slots *Slots, done func(), err error) {
	if a.slots != nil {
		return a.slots, func() {}, nil
	}
	tree, done := a.Tree, func() {}
	if tree == nil {
		work, err := os.MkdirTemp("", "mutate-tree-")
		if err != nil {
			return nil, nil, err
		}
		tree, done = NewTree(work), func() { _ = os.RemoveAll(work) }
	}
	return &Slots{room: fixedRoom(1), free: []*Tree{tree}, all: []*Tree{tree}}, done, nil
}

// buildsWith is whether the package in dir builds with overlay in place.
func buildsWith(ctx context.Context, dir, overlay string) (bool, error) {
	build := exec.CommandContext(ctx, "go", "build", "-overlay", overlay, "-o", os.DevNull, ".")
	work, err := os.MkdirTemp("", "mutate-build-")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.RemoveAll(work) }()
	workIn(build, dir, work)
	_, err = compile(ctx, "alone: build the package", build)
	// A build the cancellation killed failed, and would read as the edit not building.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	return err == nil, nil
}

// runPackage builds the tests of the package at path, from dir, into bin, one of the tree's
// (Tree.bin), and runs them in the tree's copy of pkgDir for no longer than allowed, writing what
// they said to said. Survived where it has no test this build would run.
func runPackage(ctx context.Context, tree *Tree, bin, path, pkgDir, dir, what string, only []string, allowed Allowance, overlay string, said *strings.Builder) (Answer, error) {
	args := []string{"test", "-c", "-vet=off", "-o", bin}
	if overlay != "" {
		args = append(args, "-overlay", overlay)
	}
	build := exec.CommandContext(ctx, "go", append(args, path)...) //nolint:gosec // go test over this repository's packages
	workIn(build, dir, filepath.Dir(bin))
	out, err := compile(ctx, "alone: build "+what, build)
	said.Write(out)
	// A build the cancellation killed failed, and would read as the edit not building.
	if err := ctx.Err(); err != nil {
		return Answer{}, err
	}
	if err != nil {
		return Answer{Outcome: Unbuildable}, nil //nolint:nilerr // a build that fails is the edit's answer: it asks nothing
	}
	if _, err := os.Stat(bin); err != nil {
		return Answer{Outcome: Survived}, nil //nolint:nilerr // no test binary: the package has no tests
	}
	return runBuilt(ctx, tree, bin, path, pkgDir, what, only, allowed, said)
}

// runBuilt runs bin, the tests of the package at path runPackage built, as runPackage does.
func runBuilt(ctx context.Context, tree *Tree, bin, path, pkgDir, what string, only []string, allowed Allowance, said *strings.Builder) (Answer, error) {
	answer, err := askBinary(ctx, tree, "alone: run "+what, bin, pkgDir, testEnv(), only, allowed)
	if err != nil {
		return answer, err
	}
	countTests(path, []byte(answer.Said))
	said.WriteString(answer.Said)
	// go test's own line for the package, so what is said names who answered.
	verdict := "ok  "
	if answer.Outcome != Survived {
		verdict = "FAIL"
	}
	fmt.Fprintf(said, "%s\t%s\n", verdict, path)
	return answer, nil
}

// hasTests is whether the package in dir has a test go would build: one whose tests are all of
// another build (integration, e2e) has none, and running it would answer a pass nothing gave. A
// listing that fails is taken as tests, so go test is the one to say what is wrong.
func hasTests(ctx context.Context, l *listings, dir string) bool {
	out, err := l.list(ctx, dir, "-f", "{{if or .TestGoFiles .XTestGoFiles}}tests{{end}}", ".")
	return err != nil || strings.TrimSpace(string(out)) == "tests"
}

// Importers is, for each package directory this repository has, the directories of the packages
// whose code or tests import it directly: where Run looks for a test when the package's own let
// an edit through.
func Importers(ctx context.Context) (map[string][]string, error) {
	module, err := output("listing", exec.CommandContext(ctx, "go", "list", "-m", "-f", "{{.Path}} {{.Dir}}"))
	if err != nil {
		return nil, fmt.Errorf("mutate: reading the module: %w", err)
	}
	path, root, ok := strings.Cut(strings.TrimSpace(string(module)), " ")
	if !ok {
		return nil, fmt.Errorf("mutate: reading the module: %q is not a path and a directory", module)
	}
	// From the module's root, wherever this runs from: `./...` anywhere else is part of it. -e
	// because a package that does not build still names its imports, and one that embeds a build
	// output (the control plane's dashboard) does not build in a checkout that has not built it.
	list := exec.CommandContext(ctx, "go", "list", "-e", "-f",
		`{{.ImportPath}} {{join .Imports " "}} {{join .TestImports " "}} {{join .XTestImports " "}}`, "./...")
	list.Dir = root
	var stderr strings.Builder
	list.Stderr = &stderr
	out, err := output("listing", list)
	prefix := path + "/"
	if err != nil {
		return nil, fmt.Errorf("mutate: listing the packages: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return importersFrom(prefix, string(out)), nil
}

// importersFrom is Importers over `go list` output: one line per package, its path then every
// path it or its tests import.
func importersFrom(prefix, listing string) map[string][]string {
	byDir := map[string][]string{}
	for line := range strings.SplitSeq(listing, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || !strings.HasPrefix(fields[0], prefix) {
			continue
		}
		importer := "./" + strings.TrimPrefix(fields[0], prefix)
		seen := map[string]bool{}
		for _, imported := range fields[1:] {
			dir, ok := strings.CutPrefix(imported, prefix)
			if !ok || seen[dir] || imported == fields[0] {
				continue
			}
			seen[dir] = true
			byDir[dir] = append(byDir[dir], importer)
		}
	}
	for dir := range byDir {
		sort.Strings(byDir[dir])
	}
	return byDir
}
