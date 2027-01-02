package mutate

import (
	"cmp"
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math/big"
	"os"
	"os/exec"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// SQL that a package embeds (go:embed) is code its tests run, as much as its Go is: spin fills
// a column at an upgrade with an expression from a text file its schema package embeds, which
// its migrations run, and no edit of one was ever asked of the tests (go-tools#239). A file the
// run is told is SQL (-text) is broken on the lines a change touched, as Go is: a comparison
// moved, AND for OR, a condition negated, a number moved by one. It is built into the package
// that embeds it, through an overlay of its own, and asked of that package's tests and its
// importers'.

// Embedded is, for each file a package of this module embeds from its code - not its tests,
// whose files are no code under test - the directory of that package, both from the module's
// root, as Importers names a package.
func Embedded(ctx context.Context) (map[string]string, error) {
	module, err := output("listing", exec.CommandContext(ctx, "go", "list", "-m", "-f", "{{.Dir}}"))
	if err != nil {
		return nil, fmt.Errorf("mutate: reading the module: %w", err)
	}
	root := strings.TrimSpace(string(module))
	// -e for the reason Importers has it. A name a package embeds holds no NUL, which is what
	// the listing puts between them.
	list := exec.CommandContext(ctx, "go", "list", "-e", "-f", "{{.Dir}}{{range .EmbedFiles}}{{\"\\x00\"}}{{.}}{{end}}", "./...")
	list.Dir = root
	out, err := output("listing", list)
	if err != nil {
		return nil, fmt.Errorf("mutate: listing what the packages embed: %w", err)
	}
	return embeddedFrom(root, string(out))
}

// embeddedFrom is Embedded over the listing: one line per package, its directory, then each
// file it embeds from there.
func embeddedFrom(root, listing string) (map[string]string, error) {
	out := map[string]string{}
	for line := range strings.SplitSeq(listing, "\n") {
		dir, files, ok := strings.Cut(line, "\x00")
		if !ok {
			continue
		}
		pkg, err := filepath.Rel(root, dir)
		if err != nil {
			return nil, fmt.Errorf("mutate: %s is not under the module's root %s: %w", dir, root, err)
		}
		for file := range strings.SplitSeq(files, "\x00") {
			out[filepath.ToSlash(filepath.Join(pkg, file))] = filepath.ToSlash(pkg)
		}
	}
	return out, nil
}

// isText is whether path, from the repository's root, is a file of SQL by one of patterns
// (path.Match): one the run was told holds it. Go never is: its edits are Plan's.
func isText(path string, patterns []string) bool {
	if strings.HasSuffix(path, ".go") {
		return false
	}
	for _, p := range patterns {
		// A malformed pattern matches nothing: Match answers false with its error.
		if ok, _ := pathpkg.Match(p, path); ok {
			return true
		}
	}
	return false
}

// PlanText is every edit of the SQL in path, a file the package in pkg embeds, on the lines
// changed names: as Plan is of Go.
func PlanText(path, pkg string, changed map[int]bool) ([]Mutation, error) {
	return planText(path, pkg, changed, withoutExempt)
}

// ExemptedText is every edit of the SQL in path that a mutate-exempt reason leaves out of
// PlanText, as Exempted is of Go.
func ExemptedText(path, pkg string) ([]Mutation, error) {
	return planText(path, pkg, nil, onlyExempt)
}

// StaleTextExempts is the first line of every mutate-exempt reason in the SQL in path that
// covers no edit this tool would make there, as StaleExempts is of Go.
func StaleTextExempts(path string) ([]int, error) {
	source, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	edited := map[int]bool{}
	for _, e := range sqlEdits(string(source)) {
		edited[e.line] = true
	}
	var stale []int
	for _, r := range textReasons(string(source)) {
		covers := false
		for line := r.from; line <= r.to; line++ {
			covers = covers || edited[line] || edited[line+1]
		}
		if !covers {
			stale = append(stale, r.from)
		}
	}
	return stale, nil
}

func planText(path, pkg string, changed map[int]bool, which exempts) ([]Mutation, error) {
	source, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	exempt := map[int]int{}
	for _, r := range textReasons(string(source)) {
		for line := r.from; line <= r.to; line++ {
			exempt[line] = r.from
		}
	}
	lines := strings.Split(string(source), "\n")
	var out []Mutation
	// Among every edit of the file, changed or not: the lines a change touches are not what an
	// edit is known by (Mutation.nth).
	alike := map[[3]string]int{}
	for _, e := range sqlEdits(string(source)) {
		text := strings.TrimSpace(lines[e.line-1])
		known := [3]string{lead(lines[e.line-1]), e.what, text}
		nth := alike[known]
		alike[known]++
		if changed != nil && !changed[e.line] {
			continue
		}
		reason := cmp.Or(exempt[e.line], exempt[e.line-1])
		if (reason != 0) != (which == onlyExempt) {
			continue
		}
		out = append(out, Mutation{
			File: path, Pkg: pkg, Line: e.line, Func: lead(lines[e.line-1]), What: e.what, Reason: reason,
			Start: e.start, End: e.end, With: e.with, text: text, nth: nth,
		})
	}
	return out, nil
}

// lead is what a line of SQL is named by in a report, as a Go edit is by its function: its first
// three words, which in an allow file are what it does and to which column.
func lead(line string) string {
	fields := strings.Fields(line)
	return strings.Join(fields[:min(len(fields), 3)], " ") // mutate-exempt: how much of the line names it, not what the edit is
}

// textReason is the lines a mutate-exempt reason in SQL is written on: a block of whole lines of
// comment, one of which starts with the marker, or the comment that ends a line of code.
type textReason struct{ from, to int }

// textReasons is every mutate-exempt reason in source, a file of SQL.
func textReasons(source string) []textReason {
	var (
		out         []textReason
		block, last int // the first and the last line of the comment lines this is in, 0 for none
		marked      bool
	)
	end := func() {
		if marked {
			out = append(out, textReason{block, last})
		}
		block, marked = 0, false
	}
	for i, line := range strings.Split(source, "\n") {
		n := i + 1
		text, whole := commentOf(line)
		if !whole {
			end()
			if strings.HasPrefix(text, "mutate-exempt:") {
				out = append(out, textReason{n, n})
			}
			continue
		}
		if block == 0 {
			block = n
		}
		last = n
		marked = marked || strings.HasPrefix(text, "mutate-exempt:")
	}
	end()
	return out
}

// commentOf is the text of line's comment, trimmed, and whether the line is all comment: one
// that starts with #, -- or //. Otherwise it is the -- comment that ends a line of code, and
// empty where it has none.
func commentOf(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	for _, marker := range []string{"#", "--", "//"} {
		if rest, ok := strings.CutPrefix(trimmed, marker); ok {
			return strings.TrimSpace(rest), true
		}
	}
	for _, t := range sqlTokens(line) {
		if t.kind == tokComment {
			return strings.TrimSpace(strings.TrimPrefix(t.text, "--")), false
		}
	}
	return "", false
}

// tokKind is what a token of SQL is.
type tokKind int

const (
	tokWord tokKind = iota
	tokNumber
	tokOperator
	tokPunct
	tokQuoted
	tokComment
	tokSpace
	tokTag // a dollar quote's, which opens a string or a DO's body
)

// sqlToken is one token of SQL: its text, the byte it starts at, and its line, from 1.
type sqlToken struct {
	text string
	at   int
	line int
	kind tokKind
}

// sqlLexeme is the token of SQL at the start of what is left, by its group: space, a comment,
// a parameter, a dollar quote's tag, a string or a quoted name - E'...' takes a backslash before
// a quote as the quote itself - a word, a number, operators, and any other one character.
var sqlLexeme = regexp.MustCompile(`\A(?:(\s+)` +
	`|(--[^\n]*|/\*(?s:.*?)(?:\*/|\z))` +
	`|(\$[0-9]+)` +
	`|(\$(?:[\p{L}_][\p{L}\p{N}_]*)?\$)` +
	`|([Ee]'(?:[^'\\]|\\(?s:.)|'')*(?:'|\z)|'(?:[^']|'')*(?:'|\z)|"(?:[^"]|"")*(?:"|\z))` +
	`|([\p{L}_][\p{L}\p{N}_$]*)` +
	`|([0-9][\p{L}\p{N}_.]*)` +
	"|([-+*/<>=~!@#%^&|`?:]+)" +
	`|(?s:(.)))`)

// lexemeKinds are what each of sqlLexeme's groups is, from its first; a tag is told apart after.
var lexemeKinds = []tokKind{tokSpace, tokComment, tokWord, tokTag, tokQuoted, tokWord, tokNumber, tokOperator, tokPunct}

// sqlTokens is source cut into tokens, as PostgreSQL cuts it. A line whose first character
// other than a space is # or // is all comment, as the allow files write theirs. A string, a
// quoted name and a dollar-quoted string are each one token, never broken: what is in them is
// data, or SQL another statement runs, which this cannot tell apart. The body of a DO is code,
// and is cut as the rest is, up to the tag that opened it.
func sqlTokens(source string) []sqlToken {
	var (
		out  []sqlToken
		body string // the tag of the DO whose body this is in
		prev string // the token before, not a space
	)
	line, start := 1, true
	for i := 0; i < len(source); {
		rest := source[i:]
		// Each group matches one character at least, and the last any one, so the match is
		// never empty, and the first group that is not empty is the one that matched. The
		// token is the match, or what it starts, and the loop takes it whole: no index read
		// here can leave it empty and the loop where it is.
		text := sqlLexeme.FindString(rest)
		kind := lexemeKinds[slices.IndexFunc(sqlLexeme.FindStringSubmatch(rest)[1:], func(g string) bool { return g != "" })]
		switch {
		case start && (strings.HasPrefix(rest, "#") || strings.HasPrefix(rest, "//")):
			comment, _, _ := strings.Cut(rest[len(text):], "\n")
			kind, text = tokComment, text+comment
		case kind == tokOperator:
			text = operatorOf(text)
		case kind == tokTag:
			kind, text, body = tagged(rest, text, body, prev)
		}
		if kind == tokSpace {
			start = start || strings.Contains(text, "\n")
		} else {
			out = append(out, sqlToken{text: text, at: i, line: line, kind: kind})
			start, prev = false, text
		}
		line += strings.Count(text, "\n")
		i += len(text)
	}
	return out
}

// tagged is the token a dollar quote's tag, which rest starts with, starts, and the DO's body this
// is in after it: the tag alone where it ends that body or starts one after a DO, and otherwise
// a string up to the tag again, or to the end.
func tagged(rest, tag, body, prev string) (tokKind, string, string) {
	switch {
	case tag == body:
		return tokPunct, tag, ""
	case strings.EqualFold(prev, "do"):
		return tokPunct, tag, tag
	}
	if _, after, found := strings.Cut(rest[len(tag):], tag); found {
		return tokQuoted, rest[:len(rest)-len(after)], body
	}
	return tokQuoted, rest, body
}

// operatorOf is the operator op starts with, op a run of the characters operators are made of,
// as PostgreSQL reads it: up to a comment, and not ending in + or - unless it holds one of
// ~!@#%^&|`?, so x>-1 compares x with -1.
func operatorOf(op string) string {
	for _, comment := range []string{"--", "/*"} {
		if at := strings.Index(op, comment); at > 0 {
			op = op[:at]
		}
	}
	if !strings.ContainsAny(op, "~!@#%^&|`?") {
		op = op[:max(1, len(strings.TrimRight(op, "+-")))]
	}
	return op
}

// textEdit is one edit of a file of SQL: its bytes [start, end), on line, become with.
type textEdit struct {
	line       int
	start, end int
	with, what string
}

// comparisons are what each comparison becomes: its bound moved onto or past the value it is
// held to, and equal for unequal.
var comparisons = map[string]string{
	"=": "<>", "<>": "=", "!=": "=",
	"<": "<=", "<=": "<", ">": ">=", ">=": ">",
}

// sqlEdits is every edit of the SQL in source that changes what it decides: each comparison
// moved (comparisons), AND for OR and OR for AND, a NOT taken away, TRUE for FALSE and FALSE for
// TRUE, a searched CASE's condition negated, and an integer made one more. Not the = of a SET,
// which is no comparison, nor the AND of a BETWEEN; nor what a CREATE or an ALTER says, which is
// the schema's shape and its plan's to hold, not a decision; nor the 1 an EXISTS selects, which
// nothing reads.
func sqlEdits(source string) []textEdit {
	e := sqlEditor{source: source, assigning: map[int]bool{}, between: map[int]int{}}
	for _, t := range sqlTokens(source) {
		if t.kind != tokComment {
			e.code = append(e.code, t)
		}
	}
	// Ended by a token that is none, so every token has one after it (next).
	e.code = append(e.code, sqlToken{kind: tokSpace})
	for i, t := range e.code {
		switch t.kind {
		case tokPunct:
			e.punct(t)
		case tokOperator:
			if to, ok := comparisons[t.text]; ok && (t.text != "=" || !e.assigning[e.depth]) {
				e.edit(t, t.at+len(t.text), to, fmt.Sprintf("%s becomes %s", t.text, to))
			}
		case tokNumber:
			// An integer of any size: a numeric holds more digits than an int64.
			v, ok := new(big.Int).SetString(t.text, 10)
			if ok && (t.text != "1" || e.before(i, 3) != "EXISTS ( SELECT") {
				more := v.Add(v, big.NewInt(1)).String()
				e.edit(t, t.at+len(t.text), more, fmt.Sprintf("%s becomes %s", t.text, more))
			}
		case tokWord:
			e.keyword(i, t)
		}
	}
	return e.out
}

// sqlEditor is where sqlEdits is in its source: the tokens it reads, and what it is inside.
type sqlEditor struct {
	source string
	code   []sqlToken // every token but the comments
	out    []textEdit
	depth  int  // of parentheses
	shape  bool // in a CREATE or an ALTER, up to its ;
	// assigning is, by depth, whether these are a SET's assignments.
	assigning map[int]bool
	// between is, by depth, the BETWEENs whose AND is still to come.
	between map[int]int
	// searched is, of each CASE open, whether it is searched: CASE WHEN, with no operand.
	searched []bool
}

func (e *sqlEditor) edit(t sqlToken, end int, with, what string) {
	if !e.shape {
		e.out = append(e.out, textEdit{line: t.line, start: t.at, end: end, with: with, what: what})
	}
}

// before is the n tokens before the i-th, fewer at the start, in capitals and between spaces.
func (e *sqlEditor) before(i, n int) string {
	var words []string
	for _, t := range e.code[max(0, i-n):i] {
		words = append(words, strings.ToUpper(t.text))
	}
	return strings.Join(words, " ")
}

// next is the token after the i-th, in capitals: empty after the last.
func (e *sqlEditor) next(i int) string {
	return strings.ToUpper(e.code[i+1].text)
}

func (e *sqlEditor) punct(t sqlToken) {
	switch t.text {
	case "(":
		e.depth++
	case ")":
		delete(e.assigning, e.depth)
		delete(e.between, e.depth)
		e.depth--
	case ";":
		e.shape = false
		clear(e.assigning)
		clear(e.between)
	}
}

// opposites is each word an edit turns into its opposite.
var opposites = map[string]string{"AND": "OR", "OR": "AND", "TRUE": "FALSE", "FALSE": "TRUE"}

// keyword is the edits of the i-th token, t, a word, and what it says the words after it are in.
func (e *sqlEditor) keyword(i int, t sqlToken) {
	w := strings.ToUpper(t.text)
	if e.scope(i, w) {
		return
	}
	end := t.at + len(t.text)
	switch w {
	case "NOT":
		for end < len(e.source) && (e.source[end] == ' ' || e.source[end] == '\t') {
			end++
		}
		e.edit(t, end, "", "the NOT is dropped")
	case "WHEN":
		if n := len(e.searched); n > 0 && e.searched[n-1] {
			e.edit(t, end, t.text+" "+sameCase(t.text, "NOT"), "its condition is negated")
		}
	default:
		if to, ok := opposites[w]; ok {
			e.edit(t, end, sameCase(t.text, to), fmt.Sprintf("%s becomes %s", w, to))
		}
	}
}

// scope is whether w, the i-th token's word, says what the words after it are in, and keeps
// what it says; such a word is no edit of its own, as the AND of a BETWEEN is not.
func (e *sqlEditor) scope(i int, w string) bool {
	switch w {
	case "CREATE", "ALTER":
		e.shape = true
	case "SET":
		e.assigning[e.depth] = true
	case "FROM":
		// IS [NOT] DISTINCT FROM compares, inside what is assigned.
		if e.before(i, 1) != "DISTINCT" {
			delete(e.assigning, e.depth)
		}
	case "WHERE", "RETURNING":
		delete(e.assigning, e.depth)
	case "BETWEEN":
		e.between[e.depth]++
	case "AND":
		if e.between[e.depth] == 0 {
			return false
		}
		e.between[e.depth]--
	case "CASE":
		e.searched = append(e.searched, e.next(i) == "WHEN")
	case "END":
		if n := len(e.searched); n > 0 && e.next(i) != "IF" && e.next(i) != "LOOP" {
			e.searched = e.searched[:n-1]
		}
	default:
		return false
	}
	return true
}

// sameCase is to, written in lower case where like is.
func sameCase(like, to string) string {
	if strings.ToLower(like) == like {
		return strings.ToLower(to)
	}
	return to
}

// Readers is, of importers, the packages that import the one in pkg, those that can read file,
// which it embeds: the ones that name the variable file is embedded in, where that variable is
// exported and the package's own code reads it nowhere - as spin's schema.Allow is, which only
// migrate names, of the six packages that import the schema. Every one of importers otherwise:
// a variable the package reads itself reaches whoever calls what reads it, and one that is not
// exported only through that. An edit of file is asked of these alone: the rest cannot tell it
// from the file as it is, and running them once for each edit cost spin's whole schema's
// importers, its longest packages among them.
func Readers(pkg, file string, importers []string) []string {
	name, vars := embeddedIn(pkg, file)
	if len(vars) == 0 {
		return importers
	}
	for _, v := range vars {
		if !v.alone {
			return importers
		}
	}
	path, _ := importPath(pkg)
	if path == "" {
		return importers
	}
	readers := []string{}
	for _, importer := range importers {
		if namesAny(importer, path, name, vars) {
			readers = append(readers, importer)
		}
	}
	return readers
}

// embedVar is a variable a package embeds files in, and whether it is exported and read
// nowhere in the package's own code: alone, what reads it is who names it.
type embedVar struct {
	name  string
	alone bool
}

// embeddedIn is the name of the package in pkg, and the variables its code embeds file in.
// None where its code cannot be read: then nothing is known of who reads file.
func embeddedIn(pkg, file string) (string, []embedVar) {
	rel, err := filepath.Rel(pkg, file)
	if err != nil {
		return "", nil
	}
	rel = filepath.ToSlash(rel)
	fset := token.NewFileSet()
	var (
		files []*ast.File
		name  string
	)
	entries, err := os.ReadDir(pkg)
	if err != nil {
		return "", nil
	}
	for _, e := range entries {
		if !asked(filepath.ToSlash(filepath.Join(pkg, e.Name()))) {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(pkg, e.Name()), nil, parser.ParseComments)
		if err != nil {
			return "", nil
		}
		files, name = append(files, f), f.Name.Name
	}
	var vars []embedVar
	for _, f := range files {
		for _, decl := range f.Decls {
			// A //go:embed is over one var only: no const, nor a spec of a group of them.
			gen, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				// Over a var of its own the directive is the declaration's, and over one in
				// parentheses the spec's.
				if len(vs.Names) == 1 && embeds(cmp.Or(vs.Doc, gen.Doc), rel) {
					v := vs.Names[0]
					vars = append(vars, embedVar{name: v.Name, alone: v.IsExported() && !readIn(files, v)})
				}
			}
		}
	}
	return name, vars
}

// embeds is whether the //go:embed lines of doc name rel, a file below the package's
// directory: a pattern that matches it, or a directory it is in.
func embeds(doc *ast.CommentGroup, rel string) bool {
	if doc == nil {
		return false
	}
	for _, c := range doc.List {
		patterns, ok := strings.CutPrefix(c.Text, "//go:embed ")
		if !ok {
			continue
		}
		for _, p := range strings.Fields(patterns) {
			if unquoted, err := strconv.Unquote(p); err == nil {
				p = unquoted
			}
			p = strings.TrimPrefix(p, "all:")
			for at := rel; at != "."; at = pathpkg.Dir(at) {
				if ok, _ := pathpkg.Match(p, at); ok {
					return true
				}
			}
		}
	}
	return false
}

// readIn is whether any of files names v other than where it is declared.
func readIn(files []*ast.File, v *ast.Ident) bool {
	read := false
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id != v && id.Name == v.Name {
				read = true
			}
			return !read
		})
	}
	return read
}

// namesAny is whether a Go file of the package in importer, its tests' too, names one of vars
// of the package at path, named name where it is imported without one of its own. A file that
// cannot be read is taken as naming them.
func namesAny(importer, path, name string, vars []embedVar) bool {
	matches, _ := filepath.Glob(filepath.Join(importer, "*.go"))
	for _, file := range matches {
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			return true
		}
		local := ""
		for _, spec := range f.Imports {
			if imported, _ := strconv.Unquote(spec.Path.Value); imported == path {
				local = name
				if spec.Name != nil {
					local = spec.Name.Name
				}
			}
		}
		if local == "." {
			return true
		}
		named := false
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if x, ok := sel.X.(*ast.Ident); ok && x.Name == local && slices.ContainsFunc(vars, func(v embedVar) bool { return v.name == sel.Sel.Name }) {
					named = true
				}
			}
			return !named
		})
		if named {
			return true
		}
	}
	return false
}
