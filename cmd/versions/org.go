package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"

	retrying "github.com/spin-stack/go-tools/internal/fetch"
	"github.com/spin-stack/go-tools/versions"
	"github.com/spin-stack/go-tools/versions/upstream"
)

const api = "https://api.github.com/"

// goTools is this module, which a repository whose code imports it has in its go.mod.
const goTools = "github.com/spin-stack/go-tools"

// repository is one repository as check -org finds it on GitHub, at its default branch.
type repository struct {
	name string // owner/name
	// files is where the entries of each versions.yaml read stand. None, with nothing lost, is a
	// repository that pins nothing.
	files []pinFile
	// goTools is go.mod's version of go-tools when it is behind latest, the module's newest.
	goTools, latest string
	// open is the open pull requests that move a pin already.
	open []pull
	// lost is what could not be read, each error naming it: a count without it is not the whole.
	lost []error
}

type pinFile struct {
	path string
	rows []upstream.Status
}

// checkOrg is check for every repository of a GitHub organization that is not archived, and for
// the ones named besides, owner/name. Each file is read from GitHub: a checkout may be old, or on
// another branch.
func checkOrg(ctx context.Context, w io.Writer, org string, also []string, byTask bool) error {
	for _, name := range also {
		if !repositoryName.MatchString(name) {
			return fmt.Errorf("check: with -org a name is a repository's, owner/name, and %q is not one", name)
		}
	}
	// Without a token GitHub lists the public repositories alone and says nothing of the others.
	token := retrying.Token(ctx)
	if token == "" {
		return unread{errors.New("check: -org lists an organization's repositories, the private ones too, with GITHUB_TOKEN, GH_TOKEN or gh's login, and there is none")}
	}
	// gh's own goes where the upstreams' reads look for one.
	if os.Getenv("GITHUB_TOKEN") == "" {
		if err := os.Setenv("GH_TOKEN", token); err != nil { // mutate-exempt: the name is one a process can set
			return err
		}
	}
	names, err := repositories(ctx, org)
	if err != nil {
		return unread{fmt.Errorf("check: the repositories of %s could not be listed: %w", org, err)}
	}
	names = append(names, also...)
	slices.SortStableFunc(names, func(a, b string) int { return cmp.Compare(strings.ToLower(a), strings.ToLower(b)) })
	names = slices.CompactFunc(names, strings.EqualFold)

	latest := sync.OnceValues(func() (string, error) { return latestGoTools(ctx) })
	found := make([]repository, len(names))
	slots := make(chan struct{}, 16) // GitHub refuses more than a hundred requests at once
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			found[i] = read(ctx, name, latest)
		})
	}
	wg.Wait()
	return report(w, found, byTask)
}

var repositoryName = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)

// repositories is each repository of org the token sees, archived ones apart.
func repositories(ctx context.Context, org string) ([]string, error) {
	listed, err := pages[struct {
		Name     string `json:"full_name"`
		Archived bool   `json:"archived"`
	}](ctx, "orgs/"+url.PathEscape(org)+"/repos")
	var names []string
	for _, r := range listed {
		if !r.Archived {
			names = append(names, r.Name)
		}
	}
	return names, err
}

// read is the repository name: its files of pins, each held to its upstreams, and when it has any,
// its go.mod and its open pull requests.
func read(ctx context.Context, name string, latest func() (string, error)) repository {
	r := repository{name: name}
	files, err := list(ctx, name)
	if err != nil {
		r.lost = append(r.lost, err)
		return r
	}
	for _, f := range files {
		if !isPins(f.Path) {
			continue
		}
		raw, err := f.read(ctx, name)
		if err != nil {
			r.lost = append(r.lost, err)
			continue
		}
		v, err := versions.Parse(raw)
		if err != nil {
			r.lost = append(r.lost, fmt.Errorf("%s: %w", f.Path, err))
			continue
		}
		r.files = append(r.files, pinFile{f.Path, upstream.Check(ctx, v)})
	}
	if r.pinsNothing() {
		return r
	}
	if i := slices.IndexFunc(files, func(f file) bool { return f.Path == "go.mod" }); i >= 0 {
		r.goTools, r.latest, err = files[i].goTools(ctx, name, latest)
		if err != nil {
			r.lost = append(r.lost, err)
		}
	}
	open, err := pages[pull](ctx, "repos/"+name+"/pulls")
	if err != nil {
		r.lost = append(r.lost, fmt.Errorf("its open pull requests: %w", err))
	}
	for _, p := range open {
		changes, err := pages[change](ctx, "repos/"+name+"/pulls/"+strconv.Itoa(p.Number)+"/files")
		if err != nil {
			r.lost = append(r.lost, fmt.Errorf("what %s changes: %w", p.URL, err))
		}
		if slices.ContainsFunc(changes, change.movesAPin) {
			r.open = append(r.open, p)
		}
	}
	return r
}

func (r repository) pinsNothing() bool { return len(r.files)+len(r.lost) == 0 }

// rows is every entry r pins, whichever file it is in.
func (r repository) rows() []upstream.Status {
	var all []upstream.Status
	for _, f := range r.files {
		all = append(all, f.rows...)
	}
	return all
}

// isPins is whether a repository's file is one of its pins: a versions.yaml anywhere in it but in
// a test's data.
func isPins(file string) bool {
	return path.Base(file) == versions.File && !slices.Contains(strings.Split(file, "/"), "testdata")
}

// file is one a repository has at its default branch.
type file struct {
	Path string `json:"path"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
}

// list is every file of the repository name, none for one with no commit.
func list(ctx context.Context, name string) ([]file, error) {
	var tree struct {
		Files     []file `json:"tree"`
		Truncated bool   `json:"truncated"`
	}
	err := retrying.JSON(ctx, api+"repos/"+name+"/git/trees/HEAD?recursive=1", &tree)
	if status := (*retrying.StatusError)(nil); errors.As(err, &status) && status.Code == http.StatusConflict {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if tree.Truncated {
		return nil, errors.New("it has too many files for GitHub to list, and a versions.yaml may be among those left out")
	}
	return slices.DeleteFunc(tree.Files, func(f file) bool { return f.Type != "blob" }), nil
}

func (f file) read(ctx context.Context, name string) ([]byte, error) {
	var blob struct {
		Content []byte `json:"content"`
	}
	if err := retrying.JSON(ctx, api+"repos/"+name+"/git/blobs/"+f.SHA, &blob); err != nil {
		return nil, fmt.Errorf("%s: %w", f.Path, err)
	}
	return blob.Content, nil
}

// goTools is the version of go-tools that f, a go.mod, requires and the module's latest, when the
// one is behind the other; "" when it is not, and for a go.mod without go-tools.
func (f file) goTools(ctx context.Context, name string, latest func() (string, error)) (has, newest string, err error) {
	raw, err := f.read(ctx, name)
	if err != nil {
		return "", "", err
	}
	mod, err := modfile.ParseLax(f.Path, raw, nil)
	if err != nil {
		return "", "", err
	}
	i := slices.IndexFunc(mod.Require, func(r *modfile.Require) bool { return r.Mod.Path == goTools })
	if i < 0 {
		return "", "", nil
	}
	newest, err = latest()
	if err != nil {
		return "", "", fmt.Errorf("go-tools' latest, for %s's %s: %w", f.Path, mod.Require[i].Mod.Version, err)
	}
	if semver.Compare(mod.Require[i].Mod.Version, newest) >= 0 {
		return "", "", nil
	}
	return mod.Require[i].Mod.Version, newest, nil
}

// latestGoTools is the version `go get github.com/spin-stack/go-tools@latest` takes.
func latestGoTools(ctx context.Context) (string, error) {
	var module struct{ Version string }
	if err := retrying.JSON(ctx, "https://proxy.golang.org/"+goTools+"/@latest", &module); err != nil {
		return "", err
	}
	if !semver.IsValid(module.Version) {
		return "", fmt.Errorf("proxy.golang.org says it is %q, which is no version", module.Version)
	}
	return module.Version, nil
}

// change is one file a pull request changes, as the API answers it.
type change struct {
	Filename string `json:"filename"`
	Patch    string `json:"patch"`
}

// movesAPin is whether c is of a file of pins, or of go-tools' line in go.mod. It is asked of the
// files and not of the branch: a person's bump is on a branch of any name.
func (c change) movesAPin() bool {
	if c.Filename != "go.mod" {
		return isPins(c.Filename)
	}
	return slices.ContainsFunc(strings.Split(c.Patch, "\n"), func(line string) bool {
		return strings.HasPrefix(line, "+") && strings.Contains(line, goTools+" ")
	})
}

// pages is every item of the list GitHub's API has at path, to the first page with none: a page
// can be short and not the last.
func pages[T any](ctx context.Context, path string) ([]T, error) {
	var all []T
	for page := 1; ; page++ {
		var some []T
		if err := retrying.JSON(ctx, api+path+"?per_page=100&page="+strconv.Itoa(page), &some); err != nil {
			return all, err
		}
		if len(some) == 0 {
			return all, nil
		}
		all = append(all, some...)
	}
}

// report prints a block for each repository that pins something, the names of the ones that pin
// nothing, and the count; it fails as check does, for all of them together.
func report(w io.Writer, found []repository, byTask bool) error {
	var out strings.Builder
	var pinNothing []string
	var rows []upstream.Status
	blocks, holed, lost, backwards := 0, 0, 0, 0
	for _, r := range found {
		if r.pinsNothing() {
			pinNothing = append(pinNothing, r.name)
			continue
		}
		blocks++
		lost += len(r.lost)
		if r.print(&out) {
			holed++
		}
		rows = append(rows, r.rows()...)
	}
	for _, st := range rows {
		if goesBack(st) {
			backwards++
		}
	}
	all := count(rows)
	all.unread += lost
	if len(pinNothing) > 0 {
		fmt.Fprintf(&out, "no %s: %s\n", versions.File, strings.Join(pinNothing, ", "))
	}
	fmt.Fprintf(&out, "repositories with pins: %d, not read whole: %d; entries behind: %d, with a newest older than the pin: %d\n",
		blocks, holed, all.behind, backwards)
	if _, err := io.WriteString(w, out.String()); err != nil {
		return err
	}
	if blocks == 0 {
		return unread{fmt.Errorf("check: none of the %d repositories it was shown has a %s", len(found), versions.File)}
	}
	return all.verdict(byTask)
}

// print writes r's block, and answers whether something of r was not read.
func (r repository) print(w *strings.Builder) (holed bool) {
	n := count(r.rows())
	n.unread += len(r.lost)
	counts := fmt.Sprintf("%d not read", n.unread)
	if len(r.files) > 0 {
		counts = fmt.Sprintf("%d behind, %s", n.behind, counts)
	}
	fmt.Fprintf(w, "=== %s  %s\n", r.name, counts)
	for _, err := range r.lost {
		fmt.Fprintf(w, "NOT READ  %s\n", strings.Join(strings.Fields(err.Error()), " "))
	}
	for _, f := range r.files {
		fmt.Fprintf(w, "file: %s\n", f.path)
		_ = table(w, f.rows) // a strings.Builder refuses no write
		for _, st := range f.rows {
			if goesBack(st) {
				fmt.Fprintf(w, "OLDER  %s: its newest, %s, is before its pin, %s\n", st.Entry.Name, st.Newest, st.Entry.Version)
			}
		}
	}
	if r.goTools != "" {
		fmt.Fprintf(w, "go.mod: go-tools %s, and the latest is %s\n", r.goTools, r.latest)
	}
	for _, p := range r.open {
		fmt.Fprintf(w, "open: %s %s: %s\n", p.URL, p.Head.Ref, p.Title)
	}
	fmt.Fprintln(w)
	return n.unread > 0
}

// goesBack is whether an entry is behind a newest that is before its pin. check says so of a date
// and time, which it does not order (issue 249), and of an entry with another, which a bump moves
// to where that one is.
func goesBack(st upstream.Status) bool { return st.Behind && older(st.Newest, st.Entry.Version) }

// older is whether newest is before pin, by the numbers each starts with. A commit has no order.
func older(newest, pin string) bool {
	a, b := startsWith(newest), startsWith(pin)
	return a != nil && b != nil && slices.Compare(a, b) < 0
}

var (
	ordered  = regexp.MustCompile(`^v?([0-9]+(?:[.T][0-9]+)*)`)
	commitID = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// startsWith is the numbers a version starts with, its date's and its time's among them; nil for a
// commit, and for what starts with none.
func startsWith(version string) []int {
	m := ordered.FindStringSubmatch(version)
	if m == nil || commitID.MatchString(version) {
		return nil
	}
	var out []int
	for f := range strings.FieldsFuncSeq(m[1], func(r rune) bool { return r == '.' || r == 'T' }) {
		n, err := strconv.Atoi(f)
		if err != nil {
			return nil
		}
		out = append(out, n)
	}
	return out
}
