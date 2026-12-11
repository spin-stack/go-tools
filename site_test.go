package gotools_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/spin-stack/go-tools/internal/tasks"
)

const docs = "site/src/content/docs"

// The commands the site explains together on one page, not on a page named for each.
var sharedPage = map[string]string{
	"attestgate": "supply-chain.md",
	"provenance": "supply-chain.md",
	"sbom":       "supply-chain.md",
	"sign":       "supply-chain.md",
	"trustroot":  "supply-chain.md",
	"task":       "tasks.md",
}

// A reader learns a command from the site, so a command, and each flag it takes, is on the page
// that explains it: <name>.md or <name>.mdx, the pages under <name>/, or the page it shares.
func TestEveryCommandAndEachOfItsFlagsIsOnItsPage(t *testing.T) {
	cmds, err := os.ReadDir("cmd")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cmds {
		if !c.IsDir() {
			continue
		}
		name := c.Name()
		page := pageOf(t, name)
		if page == "" {
			t.Errorf("cmd/%s has no page under %s", name, docs)
			continue
		}
		if shared, ok := sharedPage[name]; ok && !regexp.MustCompile(`\b`+name+`\b`).MatchString(page) {
			t.Errorf("%s/%s does not name %s", docs, shared, name)
		}
		for _, f := range flagsOf(t, filepath.Join("cmd", name)) {
			if !regexp.MustCompile(`(^|[^\w-])-` + regexp.QuoteMeta(f) + `\b`).MatchString(page) {
				t.Errorf("cmd/%s takes -%s, which its page does not say", name, f)
			}
		}
	}
}

func pageOf(t *testing.T, name string) string {
	t.Helper()
	paths := []string{filepath.Join(docs, name+".md"), filepath.Join(docs, name+".mdx")}
	if shared, ok := sharedPage[name]; ok {
		paths = []string{filepath.Join(docs, shared)}
	}
	sub, _ := filepath.Glob(filepath.Join(docs, name, "*.md*"))
	var page strings.Builder
	for _, p := range append(paths, sub...) {
		b, err := os.ReadFile(p) //nolint:gosec // a page of this repository's site
		if err == nil {
			page.Write(b)
		}
	}
	return page.String()
}

// flagsOf is every flag the package in dir defines on a flag.FlagSet or the flag package: the
// name each String, Bool, Var, Func or kin call is given as a literal.
func flagsOf(t *testing.T, dir string) []string {
	t.Helper()
	nameAt := map[string]int{
		"String": 0, "Bool": 0, "Int": 0, "Int64": 0, "Uint": 0, "Uint64": 0, "Float64": 0, "Duration": 0, "Func": 0, "BoolFunc": 0,
		"StringVar": 1, "BoolVar": 1, "IntVar": 1, "Int64Var": 1, "UintVar": 1, "Uint64Var": 1, "Float64Var": 1, "DurationVar": 1, "Var": 1, "TextVar": 1,
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var flags []string
	fset := token.NewFileSet()
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			at, ok := nameAt[sel.Sel.Name]
			// A flag's call has its usage last, after the name and any default.
			if !ok || len(call.Args) < at+2 {
				return true
			}
			if lit, ok := call.Args[at].(*ast.BasicLit); ok && lit.Kind == token.STRING && isFlagSet(sel.X) {
				if name, err := strconv.Unquote(lit.Value); err == nil {
					flags = append(flags, name)
				}
			}
			return true
		})
	}
	return flags
}

// isFlagSet says whether x is the flag package or fs, the name every command gives its FlagSet.
func isFlagSet(x ast.Expr) bool {
	id, ok := x.(*ast.Ident)
	return ok && (id.Name == "flag" || id.Name == "fs")
}

// The include a reader copies is the line the gates read. Three pages show it, and a snippet that
// drifted from tasks.Line would be copied into every repository with a fallback that never fires:
// the pipe outside the braces is the variable followed by text, which Task looks for as a path
// (internal/tasks' TestTheDocumentedLineIsOneNamesReads).
func TestEveryPageShowsTheIncludeLineTheGatesRead(t *testing.T) {
	pages, err := filepath.Glob(filepath.Join(docs, "*.md*"))
	if err != nil {
		t.Fatal(err)
	}
	shown := 0
	for _, page := range pages {
		body, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		for n, line := range strings.Split(string(body), "\n") {
			// A page names the variable in prose too, and without a fallback that is still the
			// include. Only a line that offers one is held to offering this one.
			if !strings.Contains(line, "GO_TOOLS_TASKS") || !strings.Contains(line, "default") {
				continue
			}
			if !strings.Contains(line, tasks.Line) {
				t.Errorf("%s:%d shows an include with a fallback that is not the documented line (%s):\n%s", page, n+1, tasks.Line, line)
				continue
			}
			shown++
		}
	}
	if shown == 0 {
		t.Errorf("no page under %s shows the include line a repository writes (%s)", docs, tasks.Line)
	}
}
