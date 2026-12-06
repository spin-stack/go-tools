package tasks

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// taskExe is the Task these tests run tasks.yml under: the one `task test` runs under, which
// the Taskfile hands down as TASK_EXE - the version versions.yaml pins, as in every repository.
func taskExe(t *testing.T) string {
	t.Helper()
	exe := os.Getenv("TASK_EXE")
	if exe == "" {
		t.Fatal("TASK_EXE names no Task: these tests run tasks.yml under Task itself, so run them with `task test`")
	}
	return exe
}

// stubs is a directory of the commands tasks.yml calls, each a program that writes its name and
// arguments as a line of log and answers what a task reads from it. `versions check` fails for
// a file named behind.yaml, and as it does for an entry it could not read for one named
// unread.yaml, and with SHOW_TOKEN set `versions` also logs the tokens it was run with; `proven`
// fails when REFUSE is set, and `gh auth token` when LOGGED_OUT is.
func stubs(t *testing.T) (bin, log string) {
	t.Helper()
	bin, log = t.TempDir(), filepath.Join(t.TempDir(), "log")
	for name, answer := range map[string]string{
		"versions":  `[ -z "${SHOW_TOKEN:-}" ] || echo "GITHUB_TOKEN=${GITHUB_TOKEN:-} GH_TOKEN=${GH_TOKEN:-}" >> '` + log + `'; case "$*" in "version actionlint") echo v1.7.12 ;; *behind.yaml) exit 1 ;; *unread.yaml) exit 2 ;; esac`,
		"proven":    `[ -z "${REFUSE:-}" ]`,
		"release":   `echo v20261122.01`,
		"consumers": ``,
		"go":        ``,
		"git":       `case "$1" in rev-parse) echo 0123abc ;; esac`,
		"gh":        `case "$1" in auth) [ -z "${LOGGED_OUT:-}" ] && echo a-token ;; repo) echo o/r ;; esac`,
	} {
		script := "#!/bin/sh\necho \"" + name + " $*\" >> '" + log + "'\n" + answer + "\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil { //nolint:gosec // a program the test runs
			t.Fatal(err)
		}
	}
	return bin, log
}

// fixture is a repository: a directory with files, among them a Taskfile.yml, and the stubs first on PATH.
type fixture struct {
	t        *testing.T
	dir, log string
	env      []string
}

// including is a Taskfile that takes tasks.yml as a repository does, with vars as the include's
// and rest after it.
func including(vars, rest string) string {
	return "version: '3'\nincludes:\n  common:\n    taskfile: '{{.GO_TOOLS_TASKS}}'\n    flatten: true\n    vars: {" + vars + "}\n" + rest
}

func newRepository(t *testing.T, files map[string]string) fixture {
	t.Helper()
	bin, log := stubs(t)
	tasks, err := filepath.Abs("tasks.yml")
	if err != nil {
		t.Fatal(err)
	}
	r := fixture{t: t, dir: t.TempDir(), log: log, env: []string{
		"PATH=" + bin + string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "/bin",
		"GO_TOOLS_TASKS=" + tasks, "HOME=" + t.TempDir(),
	}}
	for name, content := range files {
		path := filepath.Join(r.dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

// task runs Task with args in the repository's directory sub, and answers what it printed,
// whether it passed, and the commands the tasks ran.
func (r fixture) task(sub string, args ...string) (out string, ok bool, ran []string) {
	r.t.Helper()
	_ = os.Remove(r.log)                                             //nolint:errcheck // absent before the first run
	cmd := exec.CommandContext(r.t.Context(), taskExe(r.t), args...) //nolint:gosec // the Task `task test` runs under
	cmd.Dir, cmd.Env = filepath.Join(r.dir, sub), r.env
	said, err := cmd.CombinedOutput()
	if logged, err := os.ReadFile(r.log); err == nil {
		ran = strings.Split(strings.TrimSuffix(string(logged), "\n"), "\n")
	}
	return string(said), err == nil, ran
}

func (r fixture) ran(want []string, args ...string) {
	r.t.Helper()
	out, ok, ran := r.task("", args...)
	if !ok || strings.Join(ran, "\n") != strings.Join(want, "\n") {
		r.t.Errorf("task %v: passed=%t and ran:\n  %s\nwant:\n  %s\n%s", args, ok, strings.Join(ran, "\n  "), strings.Join(want, "\n  "), out)
	}
}

func (r fixture) refused(says string, args ...string) (ran []string) {
	r.t.Helper()
	out, ok, ran := r.task("", args...)
	if ok || !strings.Contains(out, says) {
		r.t.Errorf("task %v: passed=%t, want a refusal saying %q:\n%s", args, ok, says, out)
	}
	return ran
}

// A repository whose Taskfile is the include and nothing else has every common task, by its own
// name and with its description, from any directory of it.
func TestARepositoryThatIncludesTheTasksHasThem(t *testing.T) {
	r := newRepository(t, map[string]string{"Taskfile.yml": including("", ""), "versions.yaml": "", "internal/x/x.go": ""})
	out, ok, _ := r.task("internal/x", "--list-all", "--json", "--no-status")
	if !ok {
		t.Fatal(out)
	}
	var listed struct {
		Tasks []struct {
			Name string `json:"name"`
			Desc string `json:"desc"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		t.Fatal(err)
	}
	has := map[string]bool{}
	for _, task := range listed.Tasks {
		has[task.Name] = task.Desc != ""
	}
	for _, name := range []string{"versions", "bump", "release", "lint:workflows", "consumers"} {
		if !has[name] {
			t.Errorf("no task %s with a description, in: %v", name, has)
		}
	}
	if len(listed.Tasks) != 5 {
		t.Errorf("%d tasks, and the repository wrote none: %v", len(listed.Tasks), has)
	}

	if out, ok, ran := r.task("internal/x", "versions"); !ok || strings.Join(ran, "\n") != "gh auth token\nversions check -task -file versions.yaml" {
		t.Errorf("from a directory of the repository, task versions passed=%t and ran %v\n%s", ok, ran, out)
	}
	r.ran([]string{"gh auth token", "versions bump -file versions.yaml golangci-lint"}, "bump", "NAME=golangci-lint")
	r.ran([]string{"gh auth token", "versions bump -file cmd/sfw/versions.yaml socket v1.2.0"}, "bump", "NAME=socket", "TO=v1.2.0", "FILE=cmd/sfw/versions.yaml")
	r.ran([]string{"gh auth token", "versions bump -file versions.yaml -back spin v20261024.01"}, "bump", "NAME=spin", "TO=v20261024.01", "BACK=1")
	if ran := r.refused("missing required variables: NAME", "bump"); len(ran) != 0 {
		t.Errorf("a bump of nothing ran %v", ran)
	}
}

// Every file of pins is asked, whichever is behind, and one behind fails the task. A file with
// an entry that could not be read fails it as that, wherever it is among files that are behind.
func TestVersionsAsksEveryFileOfPins(t *testing.T) {
	for files, status := range map[string]string{
		"versions.yaml behind.yaml cmd/sfw/versions.yaml": "exit status 1",
		"unread.yaml behind.yaml versions.yaml":           "exit status 2",
		"behind.yaml unread.yaml":                         "exit status 2",
	} {
		r := newRepository(t, map[string]string{"Taskfile.yml": including("VERSIONS_FILES: "+files, "")})
		ran := r.refused(status, "versions")
		if want := "gh auth token\nversions check -task -file " + strings.ReplaceAll(files, " ", "\nversions check -task -file "); strings.Join(ran, "\n") != want {
			t.Errorf("ran:\n%s\nwant:\n%s", strings.Join(ran, "\n"), want)
		}
	}
}

// The tasks that read upstreams read them with a token: the one a workflow set, untouched and gh
// not asked, or a person's from gh - and with none, where gh is logged out, they run all the
// same, since check says of an entry it could not read that it could not.
func TestVersionsAndBumpReadUpstreamsWithATokenWhereThereIsOne(t *testing.T) {
	for name, tc := range map[string]struct {
		env    []string
		asks   bool
		tokens string
	}{
		"a person, gh logged in":     {nil, true, "GITHUB_TOKEN= GH_TOKEN=a-token"},
		"a person, gh logged out":    {[]string{"LOGGED_OUT=1"}, true, "GITHUB_TOKEN= GH_TOKEN="},
		"a workflow's GITHUB_TOKEN":  {[]string{"GITHUB_TOKEN=the-runs"}, false, "GITHUB_TOKEN=the-runs GH_TOKEN="},
		"a workflow's GH_TOKEN":      {[]string{"GH_TOKEN=an-apps"}, false, "GITHUB_TOKEN= GH_TOKEN=an-apps"},
		"a workflow's two":           {[]string{"GITHUB_TOKEN=the-runs", "GH_TOKEN=an-apps"}, false, "GITHUB_TOKEN=the-runs GH_TOKEN=an-apps"},
		"a person's, exported empty": {[]string{"GITHUB_TOKEN=", "GH_TOKEN="}, true, "GITHUB_TOKEN= GH_TOKEN=a-token"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRepository(t, map[string]string{"Taskfile.yml": including("", "")})
			r.env = append(r.env, append(tc.env, "SHOW_TOKEN=1")...)
			var asked []string
			if tc.asks {
				asked = []string{"gh auth token"}
			}
			r.ran(append(asked, "versions check -task -file versions.yaml", tc.tokens), "versions")
			r.ran(append(asked, "versions bump -file versions.yaml task", tc.tokens), "bump", "NAME=task")
		})
	}
}

// What a repository states of its release reaches it: its proof's workflow and jobs are what
// proven is asked, and its files are on the release - of main's head, or of the commit named.
func TestReleaseIsOfTheRepositorysProofAndFiles(t *testing.T) {
	r := newRepository(t, map[string]string{"Taskfile.yml": including("RELEASE: {map: {proof: pages.yml, jobs: 'Gate,Site', files: _output/a.tar.gz _output/checksums.txt}}", "")})
	asked := "proven release -repo o/r -sha 0123abc -workflow pages.yml -events push,pull_request -ran Gate,Site -also "
	r.ran([]string{
		"git fetch --quiet --tags origin main", "gh auth token", "git rev-parse --verify origin/main^{commit}",
		"gh repo view --json nameWithOwner --jq .nameWithOwner", asked, "release 0123abc",
		"gh release create v20261122.01 _output/a.tar.gz _output/checksums.txt --repo o/r --target 0123abc --title v20261122.01 --latest --generate-notes",
	}, "release")

	// In a workflow: the token and the repository are the run's, and the commit the one it names.
	r.env = append(r.env, "GH_TOKEN=the-runs", "GITHUB_REPOSITORY=spin-stack/go-tools")
	r.ran([]string{
		"git fetch --quiet --tags origin main", "git rev-parse --verify 4567def^{commit}",
		"proven release -repo spin-stack/go-tools -sha 0123abc -workflow pages.yml -events push,pull_request -ran Gate,Site -also ", "release 0123abc",
		"gh release create v20261122.01 _output/a.tar.gz _output/checksums.txt --repo spin-stack/go-tools --target 0123abc --title v20261122.01 --latest --generate-notes",
	}, "release", "SHA=4567def")

	// A commit the gate has not passed on is not named and not released.
	r.env = append(r.env, "REFUSE=1")
	if ran := r.refused("exit status 1", "release"); ran[len(ran)-1] != asked[:len("proven release -repo ")]+"spin-stack/go-tools"+asked[len("proven release -repo o/r"):] {
		t.Errorf("after proven refused, the task went on: %v", ran)
	}
}

// RELEASE_DRY makes every refusal a release would and stops before the release: the commit is
// asked of proven and named, the files a release carries are listed, and gh creates nothing. A
// commit proven refuses is refused dry too, and so is a file that is not there.
func TestADryReleaseRefusesWhatAReleaseWouldAndReleasesNothing(t *testing.T) {
	r := newRepository(t, map[string]string{"Taskfile.yml": including("RELEASE: {map: {proof: ci.yml, jobs: Gate, files: _output/*.tar.gz _output/checksums.txt}}", ""),
		"_output/a.tar.gz": "", "_output/checksums.txt": ""})
	dry := []string{
		"git fetch --quiet --tags origin main", "gh auth token", "git rev-parse --verify origin/main^{commit}",
		"gh repo view --json nameWithOwner --jq .nameWithOwner",
		"proven release -repo o/r -sha 0123abc -workflow ci.yml -events push,pull_request -ran Gate -also ", "release 0123abc",
	}
	out, ok, ran := r.task("", "release", "RELEASE_DRY=1")
	if !ok || strings.Join(ran, "\n") != strings.Join(dry, "\n") {
		t.Errorf("a dry release passed=%t and ran:\n  %s\nwant:\n  %s\n%s", ok, strings.Join(ran, "\n  "), strings.Join(dry, "\n  "), out)
	}
	for _, says := range []string{"_output/a.tar.gz\n_output/checksums.txt\n", "RELEASE_DRY: 0123abc would be released to o/r as v20261122.01, and is not"} {
		if !strings.Contains(out, says) {
			t.Errorf("a dry release does not say %q:\n%s", says, out)
		}
	}

	bare := newRepository(t, map[string]string{"Taskfile.yml": including("RELEASE: {map: {proof: ci.yml, jobs: Gate}}", "")})
	bare.ran(dry, "release", "RELEASE_DRY=1")

	if err := os.Remove(filepath.Join(r.dir, "_output/checksums.txt")); err != nil {
		t.Fatal(err)
	}
	if ran := r.refused("_output/checksums.txt", "release", "RELEASE_DRY=1"); slices.ContainsFunc(ran, func(c string) bool { return strings.HasPrefix(c, "gh release") }) {
		t.Errorf("a dry release with a file missing ran %v", ran)
	}
	r.env = append(r.env, "REFUSE=1")
	if ran := r.refused("exit status 1", "release", "RELEASE_DRY=1"); !strings.HasPrefix(ran[len(ran)-1], "proven release ") {
		t.Errorf("after proven refused, a dry release went on: %v", ran)
	}
}

// A repository this task does not release cannot be made to: one that states nothing of its
// release, one that releases elsewhere, one that does not release, and one whose statement proves nothing are
// each refused with that reason before anything runs, whatever the command line and the
// environment say - the vars the task reads, the vars it had before, the map spelled as a string.
// spin-machine and spin-ami both have a ci.yml with a Gate job, and two words were a release.
func TestNoCommandLineReleasesARepositoryThatDoesNot(t *testing.T) {
	said := []string{
		"RELEASE=ci.yml", "RELEASE={proof: ci.yml, jobs: Gate}", `RELEASE={"proof":"ci.yml","jobs":"Gate"}`, "RELEASE=map[jobs:Gate proof:ci.yml]",
		"RELEASE_STATED=true", "RELEASE_ELSEWHERE=", "RELEASE_NONE=", "RELEASE_PROOF=ci.yml", "RELEASE_JOBS=Gate", "RELEASE_FILES=a.tar.gz",
		"GATE_WORKFLOW=ci.yml", "GATE_JOBS=Gate", "proof=ci.yml", "jobs=Gate",
	}
	for name, tc := range map[string]struct{ vars, says string }{
		"states nothing":               {"", "states no RELEASE, so nothing says how it is released"},
		"states something else":        {"VERSIONS_FILES: versions.yaml", "states no RELEASE, so nothing says how it is released"},
		"states a word":                {"RELEASE: ci.yml", "states no RELEASE, so nothing says how it is released"},
		"releases elsewhere":           {"RELEASE: {map: {elsewhere: release.yml}}", "this repository releases, but not with this task: release.yml does"},
		"does not release":             {"RELEASE: {map: {none: its workflow publishes another's}}", "this repository does not release. Its Taskfile says why (RELEASE's none): its workflow publishes another's"},
		"elsewhere, and a proof":       {"RELEASE: {map: {proof: ci.yml, jobs: Gate, elsewhere: release.yml}}", "this repository releases, but not with this task: release.yml does"},
		"none, and a proof":            {"RELEASE: {map: {proof: ci.yml, jobs: Gate, none: nothing releases it}}", "this repository does not release."},
		"names a proof and no jobs":    {"RELEASE: {map: {proof: ci.yml}}", "RELEASE names no proof and jobs"},
		"names jobs and no proof":      {"RELEASE: {map: {jobs: Gate}}", "RELEASE names no proof and jobs"},
		"names files and nothing else": {"RELEASE: {map: {files: a.tar.gz}}", "RELEASE names no proof and jobs"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRepository(t, map[string]string{"Taskfile.yml": including(tc.vars, "")})
			lines := [][]string{{"release"}, {"release", "RELEASE_DRY=1"}, append([]string{"release"}, said...), append([]string{"release", "RELEASE_DRY=1"}, said...)}
			for _, one := range said {
				lines = append(lines, []string{"release", one})
			}
			for _, args := range lines {
				if ran := r.refused(tc.says, args...); len(ran) != 0 {
					t.Errorf("task %v ran %v", args, ran)
				}
			}
			r.env = append(r.env, said...)
			if ran := r.refused(tc.says, "release"); len(ran) != 0 {
				t.Errorf("with %v in the environment, task release ran %v", said, ran)
			}
		})
	}
}

// What a repository states is what is asked, whatever the command line and the environment say
// beside it: another proof, other jobs, more files.
func TestNoCommandLineChangesWhatARepositoryStatesOfItsRelease(t *testing.T) {
	r := newRepository(t, map[string]string{"Taskfile.yml": including("RELEASE: {map: {proof: pages.yml, jobs: Site}}", "")})
	stated := []string{
		"git fetch --quiet --tags origin main", "gh auth token", "git rev-parse --verify origin/main^{commit}",
		"gh repo view --json nameWithOwner --jq .nameWithOwner",
		"proven release -repo o/r -sha 0123abc -workflow pages.yml -events push,pull_request -ran Site -also ", "release 0123abc",
		"gh release create v20261122.01 --repo o/r --target 0123abc --title v20261122.01 --latest --generate-notes",
	}
	said := []string{"RELEASE=ci.yml", "RELEASE_PROOF=ci.yml", "RELEASE_JOBS=Gate", "RELEASE_FILES=a.tar.gz", "RELEASE_ELSEWHERE=x", "RELEASE_NONE=x", "RELEASE_STATED=false"}
	r.ran(stated, append([]string{"release"}, said...)...)
	r.env = append(r.env, said...)
	r.ran(stated, "release")
}

// A repository that defines a common name itself is refused by Task, whatever task is asked for:
// the name has one meaning.
func TestARepositoryThatRedefinesACommonTaskIsRefused(t *testing.T) {
	r := newRepository(t, map[string]string{"Taskfile.yml": including("", "tasks:\n  own:\n    cmds: [echo own]\n  versions:\n    cmds: [versions check]\n")})
	for _, args := range [][]string{{"versions"}, {"own"}, {"--list-all"}} {
		if ran := r.refused("Found multiple tasks (versions)", args...); len(ran) != 0 {
			t.Errorf("task %v ran %v", args, ran)
		}
	}
}

// The workflows are read by actionlint at the repository's pin, and an action used by a tag
// fails the task: in .github, and in a second directory the repository names.
func TestLintWorkflowsHoldsEveryActionToACommit(t *testing.T) {
	const pinned = "    steps:\n      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1\n      - uses: ./.github/actions/own\n"
	const tagged = "    steps:\n      - uses: actions/checkout@v7\n"
	const lint = "go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12 -shellcheck="
	r := newRepository(t, map[string]string{"Taskfile.yml": including("", ""), ".github/workflows/ci.yml": pinned})
	r.ran([]string{"versions version actionlint", lint}, "lint:workflows")

	also := newRepository(t, map[string]string{"Taskfile.yml": including("WORKFLOWS_ALSO: site/example/.github", ""),
		".github/workflows/ci.yml": pinned, "site/example/.github/workflows/ci.yml": pinned})
	also.ran([]string{"versions version actionlint", lint + " .github/workflows/ci.yml site/example/.github/workflows/ci.yml"}, "lint:workflows")

	for name, files := range map[string]map[string]string{
		"in .github":          {"Taskfile.yml": including("", ""), ".github/workflows/ci.yml": tagged},
		"in the second place": {"Taskfile.yml": including("WORKFLOWS_ALSO: site/example/.github", ""), ".github/workflows/ci.yml": pinned, "site/example/.github/workflows/ci.yml": tagged},
	} {
		t.Run(name, func(t *testing.T) {
			newRepository(t, files).refused("actions/checkout@v7\nan action above is used by a tag its owner can move", "lint:workflows")
		})
	}
}

// consumers reads the repository's table, where it says it is, with what follows --; a
// repository with no table is told it has none.
func TestConsumersReadsTheRepositorysTable(t *testing.T) {
	r := newRepository(t, map[string]string{"Taskfile.yml": including("", ""), "consumers.toml": ""})
	r.ran([]string{"git fetch --quiet --tags origin main", "consumers -table consumers.toml -checkout o/site=../site"},
		"consumers", "--", "-checkout", "o/site=../site")

	moved := newRepository(t, map[string]string{"Taskfile.yml": including("CONSUMERS: docs/consumers.toml", ""), "docs/consumers.toml": ""})
	moved.ran([]string{"git fetch --quiet --tags origin main", "consumers -table docs/consumers.toml"}, "consumers")

	none := newRepository(t, map[string]string{"Taskfile.yml": including("", "")})
	if ran := none.refused("no consumers.toml: this repository names nobody that copies from it", "consumers"); len(ran) != 0 {
		t.Errorf("ran %v", ran)
	}
}

// go-tools sets GO_TOOLS, and each command is then its tree's.
func TestGoToolsRunsItsTreesCommands(t *testing.T) {
	r := newRepository(t, map[string]string{"Taskfile.yml": including("GO_TOOLS: 'go run ./cmd/'", ""), "consumers.toml": ""})
	r.ran([]string{"gh auth token", "go run ./cmd/versions check -task -file versions.yaml"}, "versions")
	r.ran([]string{"gh auth token", "go run ./cmd/versions bump -file versions.yaml task"}, "bump", "NAME=task")
	r.ran([]string{"git fetch --quiet --tags origin main", "go run ./cmd/consumers -table consumers.toml"}, "consumers")
}

// This repository's own Taskfile takes the common tasks from tasks.yml and writes none of them.
func TestThisRepositoryTakesTheTasksItShips(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), taskExe(t), "--dir", "../..", "--list-all", "--json", "--no-status") //nolint:gosec // the Task `task test` runs under
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var listed struct {
		Tasks []struct {
			Name     string `json:"name"`
			Location struct {
				Taskfile string `json:"taskfile"`
			} `json:"location"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(out, &listed); err != nil {
		t.Fatal(err)
	}
	from := map[string]string{}
	for _, task := range listed.Tasks {
		from[task.Name] = filepath.Base(task.Location.Taskfile)
	}
	for _, name := range []string{"versions", "bump", "release", "lint:workflows", "consumers"} {
		if from[name] != "tasks.yml" {
			t.Errorf("task %s is from %q, want tasks.yml", name, from[name])
		}
	}
}

// This repository's release:module tags SHA once, and a run after one that did, or one that met
// a GitHub not answering, passes; a tag that names another commit is refused. reads is what gh
// answers each read of the tag in turn, a commit or the status it fails with; create the status
// the create fails with, or empty for a tag made.
func TestReleaseModuleTagsTheCommitOnceWhateverGitHubAnswered(t *testing.T) {
	const sha, other = "0123abc", "4567def"
	read := "gh api repos/{owner}/{repo}/git/ref/tags/v0.0.1 --jq .object.sha"
	create := "gh api repos/{owner}/{repo}/git/refs -f ref=refs/tags/v0.0.1 -f sha=" + sha
	for name, c := range map[string]struct {
		reads, create string
		ran           []string
		says          string
	}{
		"no tag":                           {reads: "404", ran: []string{read, create}},
		"tagged already":                   {reads: sha, ran: []string{read}},
		"tagged as another":                {reads: other, ran: []string{read}, says: "v0.0.1 names " + other + ", not " + sha},
		"a read that 502s, of a tag there": {reads: "502 " + sha, create: "422", ran: []string{read, create, read}},
		"a read that 502s, of a tag there as another": {reads: "502 " + other, create: "422", ran: []string{read, create, read}, says: "v0.0.1 names " + other + ", not " + sha},
		"neither created nor read":                    {reads: "502 502", create: "502", ran: []string{read, create, read}, says: "v0.0.1 could be neither created nor read"},
	} {
		t.Run(name, func(t *testing.T) {
			bin, log := t.TempDir(), filepath.Join(t.TempDir(), "log")
			gh := "#!/bin/sh\necho \"gh $*\" >> '" + log + "'\n" +
				`case "$2" in */git/refs) [ -z "$CREATE" ] && exit 0; echo "HTTP $CREATE" >&2; exit 1 ;; esac` + "\n" +
				`answer=$(echo $READS | cut -d' ' -f$(grep -c git/ref/tags '` + log + `'))` + "\n" +
				`case "$answer" in [0-9][0-9][0-9]) echo "HTTP $answer" >&2; exit 1 ;; esac` + "\n" +
				`echo "$answer"` + "\n"
			if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o700); err != nil { //nolint:gosec // a program the test runs
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), taskExe(t), "--dir", "../..", "release:module", "SHA="+sha, "MODULE=v0.0.1") //nolint:gosec // the Task `task test` runs under
			cmd.Env = []string{
				"PATH=" + bin + string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "/bin",
				"HOME=" + t.TempDir(), "READS=" + c.reads, "CREATE=" + c.create,
			}
			out, err := cmd.CombinedOutput()
			logged, _ := os.ReadFile(log) //nolint:errcheck // absent when gh was not run, which the comparison says
			if ran := strings.Split(strings.TrimSuffix(string(logged), "\n"), "\n"); !slices.Equal(ran, c.ran) {
				t.Errorf("ran:\n  %s\nwant:\n  %s", strings.Join(ran, "\n  "), strings.Join(c.ran, "\n  "))
			}
			if passed := err == nil; passed != (c.says == "") || !strings.Contains(string(out), c.says) {
				t.Errorf("passed=%t, want a refusal saying %q (none: a pass):\n%s", passed, c.says, out)
			}
		})
	}
}

// withoutTasks is the repository as Task's own binary reads it: no GO_TOOLS_TASKS, the variable only
// go-tools' task sets. The Task is the same binary either way - go-tools' task execs it - so this is
// the whole difference between the two.
func (r fixture) withoutTasks() fixture {
	out := r
	out.env = slices.DeleteFunc(slices.Clone(r.env), func(kv string) bool { return strings.HasPrefix(kv, "GO_TOOLS_TASKS=") })
	return out
}

// A repository whose include names only the variable is one Task's own binary cannot read at all:
// the empty taskfile is the including directory, so the root includes itself. Every command, `--list`
// among them, is "include cycle detected" - and a person without go-tools' task has no Taskfile.
func TestWithoutAFallbackTasksOwnBinaryCannotReadTheTaskfile(t *testing.T) {
	r := newRepository(t, map[string]string{"Taskfile.yml": including("", "tasks:\n  build:\n    desc: What this repository builds.\n    cmds: [go build ./...]\n"), "versions.yaml": ""})
	out, ok, _ := r.withoutTasks().task("", "--list")
	if ok || !strings.Contains(out, "include cycle detected") {
		t.Errorf("task --list passed=%t, want the cycle this fallback is for:\n%s", ok, out)
	}
}

// With the fallback the repository has not got, and the include optional, Task's own binary skips the
// include and runs the repository's own tasks; the five it does not have say they do not exist. The
// same Taskfile under go-tools' task has them, which TestARepositoryThatIncludesTheTasksHasThem holds.
func TestWithAFallbackTasksOwnBinaryRunsTheRepositorysOwnTasks(t *testing.T) {
	r := newRepository(t, map[string]string{"Taskfile.yml": falling(including("", "tasks:\n  build:\n    desc: What this repository builds.\n    cmds: [go build ./...]\n")), "versions.yaml": ""})
	own := r.withoutTasks()

	out, ok, _ := own.task("", "--list")
	if !ok || !strings.Contains(out, "build") {
		t.Errorf("task --list passed=%t, want the repository's own tasks:\n%s", ok, out)
	}
	if out, ok, ran := own.task("", "build"); !ok || !slices.Equal(ran, []string{"go build ./..."}) {
		t.Errorf("task build passed=%t and ran %v\n%s", ok, ran, out)
	}
	for _, name := range []string{"versions", "bump", "release", "lint:workflows", "consumers"} {
		if out, ok, _ := own.task("", name); ok || !strings.Contains(out, `Task "`+name+`" does not exist`) {
			t.Errorf("task %s passed=%t, want it said not to exist:\n%s", name, ok, out)
		}
	}

	// And the fallback is a file the repository may commit, to say which binary carries those five.
	r = newRepository(t, map[string]string{
		"Taskfile.yml": falling(including("", "tasks:\n  build:\n    desc: What this repository builds.\n    cmds: [go build ./...]\n")),
		Fallback:       "version: '3'\ntasks:\n  versions:\n    silent: true\n    cmds:\n      - echo \"the task that carries versions is go-tools\" >&2; exit 1\n",
	})
	if out, ok, _ := r.withoutTasks().task("", "versions"); ok || !strings.Contains(out, "the task that carries versions is go-tools") {
		t.Errorf("task versions passed=%t, want the stand-in's line:\n%s", ok, out)
	}
}

// falling is a repository's include with the taskfile Task's own binary falls back to, as go-tools
// documents the line: the variable, the path, and optional so Task skips a path the repository has
// not got.
func falling(taskfile string) string {
	out := strings.Replace(taskfile, "taskfile: '"+Include+"'", "taskfile: '"+Line+"'\n    optional: true", 1)
	if out == taskfile {
		panic("the include was not replaced")
	}
	return out
}

// The line go-tools documents is one Names reads as this include, with Fallback as its fallback. It
// is prose in three pages and the advice taskgate prints, so a line that is not a template
// expression - the pipe outside the braces, say - would be copied into fifteen repositories before
// anybody saw that the fallback never fires.
func TestTheDocumentedLineIsOneNamesReads(t *testing.T) {
	names, fallback := Names(Line, Include)
	if !names || fallback != Fallback {
		t.Errorf("Names(%q, %q) = %t, %q; want true, %q", Line, Include, names, fallback, Fallback)
	}
	// And the whole of it is the expression: Task renders it, so a trailing word outside the braces
	// would be part of the path it looks for.
	if !strings.HasSuffix(Line, "}}") || strings.Count(Line, "{{") != 1 {
		t.Errorf("%q is not one template expression", Line)
	}
}
