package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	retrying "github.com/spin-stack/go-tools/internal/fetch"
)

// hub is all that check -org reaches: GitHub's API, by repository, and the module proxy.
type hub struct {
	repos map[string]onGitHub
	// refuses is each path answered with a status and not with what is there.
	refuses map[string]int
	// latest is go-tools' newest release, as the module proxy says it.
	latest string
}

// onGitHub is a repository as GitHub has it.
type onGitHub struct {
	files                                map[string]string
	archived, empty, truncated, unlisted bool
	pulls                                []pullRequest
}

// pullRequest is an open one, and the patch of each file it changes.
type pullRequest struct {
	branch, title string
	changes       map[string]string
}

// serve answers for h until the test ends, to a login with a token.
func (h hub) serve(t *testing.T) {
	t.Helper()
	t.Setenv("GITHUB_TOKEN", "tok")
	retrying.Hurried(t)
	before := http.DefaultClient.Transport
	http.DefaultClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		status, body := h.answer(t, r)
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		return &http.Response{StatusCode: status, Status: strconv.Itoa(status) + " " + http.StatusText(status),
			Body: io.NopCloser(strings.NewReader(string(raw))), Request: r, Header: http.Header{}}, nil
	})
	t.Cleanup(func() { http.DefaultClient.Transport = before })
}

type object = map[string]any

func (h hub) answer(t *testing.T, r *http.Request) (int, any) {
	if status, ok := h.refuses[r.URL.Path]; ok {
		return status, nil
	}
	if r.URL.Host == "proxy.golang.org" {
		assert.Equal(t, "/github.com/spin-stack/go-tools/@latest", r.URL.Path)
		return http.StatusOK, object{"Version": h.latest}
	}
	assert.Equal(t, "api.github.com", r.URL.Host)
	assert.Equal(t, "Bearer tok", r.Header.Get("Authorization"))
	if r.URL.Path == "/orgs/spin-stack/repos" {
		var listed []object
		for _, name := range slices.Sorted(maps.Keys(h.repos)) {
			repo := h.repos[name]
			if strings.HasPrefix(name, "spin-stack/") && !repo.unlisted {
				listed = append(listed, object{"full_name": name, "archived": repo.archived})
			}
		}
		return http.StatusOK, page(r, listed)
	}
	f := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/repos/"), "/", 3)
	if len(f) < 3 {
		return http.StatusNotFound, nil
	}
	repo, ok := h.repos[f[0]+"/"+f[1]]
	if !ok {
		return http.StatusNotFound, nil
	}
	return repo.answer(r, f[0]+"/"+f[1], f[2])
}

func (repo onGitHub) answer(r *http.Request, name, asked string) (int, any) {
	switch {
	case asked == "git/trees/HEAD" && repo.empty:
		return http.StatusConflict, object{"message": "Git Repository is empty."}
	case asked == "git/trees/HEAD":
		tree := []object{{"path": "a", "type": "tree", "sha": "0"}}
		for _, path := range slices.Sorted(maps.Keys(repo.files)) {
			tree = append(tree, object{"path": path, "type": "blob", "sha": sha(path)})
		}
		return http.StatusOK, object{"tree": tree, "truncated": repo.truncated}
	case strings.HasPrefix(asked, "git/blobs/"):
		for path, content := range repo.files {
			if asked == "git/blobs/"+sha(path) {
				// GitHub breaks a blob's base64 into lines.
				b := base64.StdEncoding.EncodeToString([]byte(content))
				return http.StatusOK, object{"encoding": "base64", "content": b[:len(b)/2] + "\n" + b[len(b)/2:] + "\n"}
			}
		}
	case asked == "pulls":
		var open []object
		for i, p := range repo.pulls {
			n := strconv.Itoa(i + 1)
			open = append(open, object{"number": i + 1, "html_url": "https://github.com/" + name + "/pull/" + n, "title": p.title, "head": object{"ref": p.branch}})
		}
		return http.StatusOK, page(r, open)
	case strings.HasPrefix(asked, "pulls/") && strings.HasSuffix(asked, "/files"):
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(asked, "pulls/"), "/files"))
		if err != nil || n > len(repo.pulls) {
			break
		}
		var changes []object
		for _, path := range slices.Sorted(maps.Keys(repo.pulls[n-1].changes)) {
			changes = append(changes, object{"filename": path, "patch": repo.pulls[n-1].changes[path]})
		}
		return http.StatusOK, page(r, changes)
	}
	return http.StatusNotFound, nil
}

// sha names a file's content by its path: no two files of a test's repository share one.
func sha(path string) string { return base64.RawURLEncoding.EncodeToString([]byte(path)) }

// page is two of the items at a time, however many the request would take: GitHub says how many a
// page holds at most, not at least.
func page(r *http.Request, items []object) []object {
	n, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || (n-1)*2 >= len(items) {
		return []object{}
	}
	return items[(n-1)*2 : min(n*2, len(items))]
}

// checkedOrg is what `versions check -org spin-stack` and args say of h: its lines, the columns of
// a row one space apart, and its failure and exit status.
func (h hub) checkedOrg(t *testing.T, args ...string) (lines []string, msg string, status int) {
	t.Helper()
	h.serve(t)
	var err error
	out := stdout(t, func() { err = run(t.Context(), append([]string{"check", "-org", "spin-stack"}, args...)) })
	for line := range strings.Lines(out) {
		lines = append(lines, strings.Join(strings.Fields(line), " "))
	}
	msg, status = failure(err)
	return lines, msg, status
}

// Files of pins no network is needed for, but where an entry's upstream is o/tool on GitHub.
const (
	currentPins = "- name: lead\n  kind: date\n  version: v1.3.0\n  track: branch\n"
	behindPins  = currentPins + "- name: lint\n  kind: date\n  version: v1.2.0\n  track: with lead\n"
	unreadPins  = "- name: db\n  kind: date\n  version: v1\n  track: github-release https://github.com/o/private\n"
)

func pinning(yaml string) onGitHub { return onGitHub{files: map[string]string{"versions.yaml": yaml}} }

// block is the lines of one repository's block.
func block(t *testing.T, lines []string, name string) []string {
	t.Helper()
	for i, l := range lines {
		if !strings.HasPrefix(l, "=== "+name+" ") {
			continue
		}
		end := i
		for lines[end] != "" {
			end++
		}
		return lines[i:end]
	}
	require.Fail(t, "no block", "%s in:\n%s", name, strings.Join(lines, "\n"))
	return nil
}

func last(lines []string) string { return lines[len(lines)-1] }

// Every repository of the organization that has a versions.yaml is a block, and every one named
// besides, once however it was named; the ones with none are named, and an archived one is not
// checked. Something behind is exit 1.
func TestCheckOfAnOrganizationIsOfEveryRepositoryWithPins(t *testing.T) {
	archived := pinning(behindPins)
	archived.archived = true
	h := hub{repos: map[string]onGitHub{
		"spin-stack/api":       pinning(behindPins),
		"spin-stack/Zeta":      pinning(behindPins),
		"spin-stack/fork":      {files: map[string]string{"versions.yaml": currentPins, "go.mod": "module x\n"}},
		"spin-stack/no-pins":   {files: map[string]string{"go.mod": "module x\n"}},
		"spin-stack/no-commit": {empty: true},
		"spin-stack/over":      archived,
		"someone/journal":      pinning(behindPins),
		"someone/unasked":      pinning(behindPins),
	}}
	lines, msg, status := h.checkedOrg(t, "someone/journal", "Spin-Stack/API")
	assert.Equal(t, []string{
		"=== someone/journal 1 behind, 0 not read",
		"file: versions.yaml",
		"NAME PINNED NEWEST",
		"lead v1.3.0 v1.3.0", //nolint:dupword // a row: its pin, then its newest
		"lint v1.2.0 v1.3.0 behind",
	}, block(t, lines, "someone/journal"))
	var blocks []string
	for _, l := range lines {
		if strings.HasPrefix(l, "=== ") {
			blocks = append(blocks, l)
		}
	}
	assert.Equal(t, []string{
		"=== someone/journal 1 behind, 0 not read",
		"=== spin-stack/api 1 behind, 0 not read",
		"=== spin-stack/fork 0 behind, 0 not read",
		"=== spin-stack/Zeta 1 behind, 0 not read",
	}, blocks)
	assert.Contains(t, lines, "no versions.yaml: spin-stack/no-commit, spin-stack/no-pins")
	assert.Equal(t, "repositories with pins: 4, not read whole: 0; entries behind: 3, with a newest older than the pin: 0", last(lines))
	assert.Equal(t, "versions: 3 behind; versions bump <name> moves one", msg)
	assert.Equal(t, 1, status)

	const theirs = behindPins + "  bump: spin-os upgrade\n"
	h = hub{repos: map[string]onGitHub{"spin-stack/api": pinning(theirs), "spin-stack/fork": pinning(theirs)}}
	_, msg, _ = h.checkedOrg(t, "-task")
	assert.Equal(t, "versions: 2 behind; the command its row names moves each, and task bump NAME=<name> moves none of them", msg)
}

// A repository's every versions.yaml is checked, wherever it is, and a test's data is none of its
// pins. Nothing behind is exit 0.
func TestCheckOfAnOrganizationIsOfEveryFileOfPins(t *testing.T) {
	tools := onGitHub{files: map[string]string{
		"versions.yaml":              currentPins,
		"cmd/one/versions.yaml":      behindPins,
		"lib/testdata/versions.yaml": behindPins,
		"testdata/x/versions.yaml":   behindPins,
		"old-versions.yaml":          behindPins,
	}}
	lines, _, status := hub{repos: map[string]onGitHub{"spin-stack/tools": tools}}.checkedOrg(t)
	got := block(t, lines, "spin-stack/tools")
	assert.Equal(t, "=== spin-stack/tools 1 behind, 0 not read", got[0])
	assert.Contains(t, got, "file: versions.yaml")
	assert.Contains(t, got, "file: cmd/one/versions.yaml")
	assert.Equal(t, 1, status)

	delete(tools.files, "cmd/one/versions.yaml")
	lines, msg, status := hub{repos: map[string]onGitHub{"spin-stack/tools": tools}}.checkedOrg(t)
	assert.Equal(t, "repositories with pins: 1, not read whole: 0; entries behind: 0, with a newest older than the pin: 0", last(lines))
	assert.Empty(t, msg)
	assert.Zero(t, status)
}

// What could not be read is a line that says what and why, counted apart from what is behind, and
// exit 2 whatever else is: a repository, a file, an entry, a pull request.
func TestCheckOfAnOrganizationSaysWhatItCouldNotRead(t *testing.T) {
	const goMod = "module x\n\nrequire github.com/spin-stack/go-tools v0.20261201.1\n"
	with := func(yaml, goMod string, pulls ...pullRequest) onGitHub {
		return onGitHub{files: map[string]string{"versions.yaml": yaml, "go.mod": goMod}, pulls: pulls}
	}
	for name, tc := range map[string]struct {
		repo    onGitHub
		refuses map[string]int
		latest  string
		head    string
		says    string
		// read is how many entries are, spin-stack/fine's one among them, and behind how many of those.
		read, behind int
	}{
		"a repository GitHub does not show": {
			repo: onGitHub{unlisted: true}, refuses: map[string]int{"/repos/spin-stack/api/git/trees/HEAD": http.StatusNotFound},
			head: "1 not read", says: "NOT READ https://api.github.com/repos/spin-stack/api/git/trees/HEAD?recursive=1 answered 404 Not Found", read: 1},
		"a repository GitHub cuts short": {
			repo: onGitHub{files: map[string]string{"versions.yaml": currentPins}, truncated: true},
			head: "1 not read", says: "NOT READ it has too many files for GitHub to list, and a versions.yaml may be among those left out", read: 1},
		"a file GitHub does not give": {
			repo: pinning(currentPins), refuses: map[string]int{"/repos/spin-stack/api/git/blobs/" + sha("versions.yaml"): http.StatusBadGateway},
			head: "1 not read", says: "NOT READ versions.yaml: https://api.github.com/repos/spin-stack/api/git/blobs/" + sha("versions.yaml") + " answered 502 Bad Gateway (tried 5 times)", read: 1},
		"a file this command refuses": {
			repo: pinning(currentPins + "  refused: yes\n"),
			head: "1 not read", says: "NOT READ versions.yaml: versions: yaml: unmarshal errors: line 5: field refused not found in type versions.Entry", read: 1},
		"an entry its upstream does not answer for": {
			repo: pinning(behindPins + unreadPins),
			head: "1 behind, 1 not read", says: "db v1 not read: versions: https://api.github.com/repos/o/private/releases/latest answered 404 Not Found", read: 3, behind: 1},
		"a go.mod GitHub does not give": {
			repo: with(currentPins, goMod), refuses: map[string]int{"/repos/spin-stack/api/git/blobs/" + sha("go.mod"): http.StatusForbidden},
			head: "0 behind, 1 not read", says: "NOT READ go.mod: https://api.github.com/repos/spin-stack/api/git/blobs/" + sha("go.mod") + " answered 403 Forbidden", read: 2},
		"a go.mod that is none": {
			repo: with(currentPins, "require {\n"),
			head: "0 behind, 1 not read", says: "NOT READ go.mod:1: usage: require module/path v1.2.3", read: 2},
		"go-tools' latest": {
			repo: with(currentPins, goMod), refuses: map[string]int{"/github.com/spin-stack/go-tools/@latest": http.StatusNotFound},
			head: "0 behind, 1 not read", says: "NOT READ go-tools' latest, for go.mod's v0.20261201.1: https://proxy.golang.org/github.com/spin-stack/go-tools/@latest answered 404 Not Found", read: 2},
		"go-tools' latest, answered with none": {
			repo: with(currentPins, goMod), latest: "",
			head: "0 behind, 1 not read", says: `NOT READ go-tools' latest, for go.mod's v0.20261201.1: proxy.golang.org says it is "", which is no version`, read: 2},
		"its pull requests": {
			repo: with(currentPins, "module x\n"), refuses: map[string]int{"/repos/spin-stack/api/pulls": http.StatusForbidden},
			head: "0 behind, 1 not read", says: "NOT READ its open pull requests: https://api.github.com/repos/spin-stack/api/pulls?per_page=100&page=1 answered 403 Forbidden", read: 2},
		"what a pull request changes": {
			repo:    with(currentPins, "module x\n", pullRequest{branch: "lint", title: "lint"}),
			refuses: map[string]int{"/repos/spin-stack/api/pulls/1/files": http.StatusForbidden},
			head:    "0 behind, 1 not read", says: "NOT READ what https://github.com/spin-stack/api/pull/1 changes: https://api.github.com/repos/spin-stack/api/pulls/1/files?per_page=100&page=1 answered 403 Forbidden", read: 2},
	} {
		t.Run(name, func(t *testing.T) {
			h := hub{repos: map[string]onGitHub{"spin-stack/api": tc.repo, "spin-stack/fine": pinning(currentPins)}, refuses: tc.refuses, latest: tc.latest}
			lines, msg, status := h.checkedOrg(t, "spin-stack/api")
			got := block(t, lines, "spin-stack/api")
			assert.Equal(t, "=== spin-stack/api "+tc.head, got[0])
			assert.Contains(t, got, tc.says)
			assert.Equal(t, fmt.Sprintf("repositories with pins: 2, not read whole: 1; entries behind: %d, with a newest older than the pin: 0", tc.behind), last(lines))
			assert.Contains(t, msg, fmt.Sprintf("versions: 1 not read, and %d behind of the %d that were: ", tc.behind, tc.read))
			assert.Equal(t, 2, status)
		})
	}
}

// An entry behind whose newest is before its pin is said so: check orders no date, and an entry
// with another goes where that one is.
func TestCheckOfAnOrganizationSaysWhichEntriesWouldGoBack(t *testing.T) {
	ahead := time.Now().UTC().Format("20060102T150405Z")
	h := hub{repos: map[string]onGitHub{"spin-stack/api": pinning(`
- {name: archive, kind: date, version: ` + ahead + `, track: today}
- {name: mirror, kind: date, version: 20260101T000000Z, track: today}
- {name: leader, kind: date, version: v2.9.2, track: branch}
- {name: follower, kind: date, version: v2.10.0, track: with leader}
`)}}
	lines, _, status := h.checkedOrg(t)
	var older []string
	for _, l := range lines {
		if strings.HasPrefix(l, "OLDER ") {
			older = append(older, l)
		}
	}
	assert.Equal(t, []string{
		"OLDER archive: its newest, " + today() + ", is before its pin, " + ahead,
		"OLDER follower: its newest, v2.9.2, is before its pin, v2.10.0",
	}, older)
	assert.Equal(t, "repositories with pins: 1, not read whole: 0; entries behind: 3, with a newest older than the pin: 2", last(lines))
	assert.Equal(t, 1, status)
}

// A version is older by its numbers and not by its letters; what has no order is not older.
func TestAVersionIsOlderByItsNumbers(t *testing.T) {
	for _, tc := range []struct {
		newest, pin string
		want        bool
	}{
		{"20260301T000000Z", "20260303T101500Z", true},
		{"20260303T000000Z", "20260303T101500Z", true},
		{"20260301T000000Z", "20260228T000000Z", false},
		{"v2.9.2", "v2.10.0", true},
		{"2.9.2", "v2.10.0", true},
		{"7.3", "7.3.1", true},
		{"7.3", "7.3-rc5", false},
		{"trixie", "trixie", false},
		{"trixie", "13", false},
		{"13", "trixie", false},
		{"1111111111111111111111111111111111111abc", "4111111111111111111111111111111111111abc", false},
		{"1", "99999999999999999999", false},
	} {
		assert.Equal(t, tc.want, older(tc.newest, tc.pin), "%s for a pin at %s", tc.newest, tc.pin)
	}
}

// An open pull request that changes a file of pins, or go-tools in go.mod, is said with its link,
// whatever its branch is called; any other is not.
func TestCheckOfAnOrganizationSaysWhatIsProposedAlready(t *testing.T) {
	const goTools = " \n-\tgithub.com/spin-stack/go-tools v0.20261201.1\n+\tgithub.com/spin-stack/go-tools v0.20261230.1\n"
	api := pinning(behindPins)
	api.pulls = []pullRequest{
		{"refresh/versions-0a1b", "versions: lint v1.3.0", map[string]string{"versions.yaml": ""}},
		{"fix/other", "a fix", map[string]string{"main.go": "", "docs/old-versions.yaml": "", "lib/testdata/versions.yaml": ""}},
		{"lint-1.3", "a newer lint", map[string]string{"main.go": "", "a.go": "", "cmd/one/versions.yaml": ""}},
		{"dependabot/go_modules/go", "go: bump the go group", map[string]string{"go.mod": goTools, "go.sum": ""}},
		{"dependabot/go_modules/x", "go: bump x, beside go-tools", map[string]string{"go.mod": " \tgithub.com/spin-stack/go-tools v0.20261201.1\n+\tx v1\n"}},
	}
	lines, _, _ := hub{repos: map[string]onGitHub{"spin-stack/api": api}}.checkedOrg(t)
	var open []string
	for _, l := range lines {
		if strings.HasPrefix(l, "open: ") {
			open = append(open, l)
		}
	}
	assert.Equal(t, []string{
		"open: https://github.com/spin-stack/api/pull/1 refresh/versions-0a1b: versions: lint v1.3.0",
		"open: https://github.com/spin-stack/api/pull/3 lint-1.3: a newer lint",
		"open: https://github.com/spin-stack/api/pull/4 dependabot/go_modules/go: go: bump the go group",
	}, open)
}

// A go.mod whose go-tools is behind the latest release is said with both versions; one at it, or
// at a commit after it, is not.
func TestCheckOfAnOrganizationSaysWhichGoModIsBehindGoTools(t *testing.T) {
	at := func(version string) onGitHub {
		repo := pinning(currentPins)
		repo.files["go.mod"] = "module x\n\nrequire (\n\tgithub.com/a/b v1.0.0\n\tgithub.com/spin-stack/go-tools " + version + "\n)\n"
		return repo
	}
	lines, _, status := hub{latest: "v0.20261230.1", repos: map[string]onGitHub{
		"spin-stack/behind": at("v0.20261201.1"),
		"spin-stack/fresh":  at("v0.20261230.1"),
		"spin-stack/past":   at("v0.20261230.2-0.20261230235959-0123456789ab"),
	}}.checkedOrg(t)
	assert.Contains(t, block(t, lines, "spin-stack/behind"), "go.mod: go-tools v0.20261201.1, and the latest is v0.20261230.1")
	assert.Equal(t, 1, strings.Count(strings.Join(lines, "\n"), "go.mod:"))
	assert.Zero(t, status, "it is said, and is no entry behind")
}

// An organization that could not be listed, or that shows no pins, is exit 2 and not an empty
// report that reads as nothing behind; a name that is no repository's is a mistake, and asks nothing.
func TestCheckOfAnOrganizationThatShowsNothingIsAnError(t *testing.T) {
	lines, msg, status := hub{refuses: map[string]int{"/orgs/spin-stack/repos": http.StatusForbidden}}.checkedOrg(t)
	assert.Empty(t, lines)
	assert.Equal(t, "versions: check: the repositories of spin-stack could not be listed: https://api.github.com/orgs/spin-stack/repos?per_page=100&page=1 answered 403 Forbidden", msg)
	assert.Equal(t, 2, status)

	lines, msg, status = hub{repos: map[string]onGitHub{"spin-stack/no-pins": {}}}.checkedOrg(t)
	assert.Contains(t, lines, "no versions.yaml: spin-stack/no-pins")
	assert.Equal(t, "versions: check: none of the 1 repositories it was shown has a versions.yaml", msg)
	assert.Equal(t, 2, status)

	lines, msg, status = hub{}.checkedOrg(t, "journal")
	assert.Empty(t, lines)
	assert.Equal(t, `versions: check: with -org a name is a repository's, owner/name, and "journal" is not one`, msg)
	assert.Equal(t, 1, status)
}

// With no token GitHub lists an organization's public repositories and says nothing of the others,
// so without one nothing is checked. gh's login is one, for the entries' upstreams too.
func TestCheckOfAnOrganizationNeedsALogin(t *testing.T) {
	h := hub{repos: map[string]onGitHub{"spin-stack/api": pinning(currentPins + unreadPins)}}
	h.serve(t)
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	var err error
	out := stdout(t, func() { err = run(t.Context(), []string{"check", "-org", "spin-stack"}) })
	assert.Empty(t, out)
	msg, status := failure(err)
	assert.Contains(t, msg, "GITHUB_TOKEN, GH_TOKEN or gh's login, and there is none")
	assert.Equal(t, 2, status)

	require.NoError(t, os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho tok\n"), 0o700)) //nolint:gosec // a program, for the test
	out = stdout(t, func() { err = run(t.Context(), []string{"check", "-org", "spin-stack"}) })
	assert.Contains(t, out, "=== spin-stack/api  0 behind, 1 not read\n")
}
