package sfw

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"go.yaml.in/yaml/v3"

	"github.com/spin-stack/go-tools/internal/shell"
)

// Finding is one thing that breaks the rule, where it is written.
type Finding struct {
	File    string
	Line    int
	Command string // the command, or the file's own name for what is not one
	Why     Why
}

// Why is which rule a finding breaks.
type Why int

const (
	// Unfirewalled is a pnpm or bun command that fetches packages without Socket Firewall.
	Unfirewalled Why = iota
	// NotTaken is npm, npx or yarn, or bun where no package.json names it: a package.json is
	// installed by the one manager it names, so it has one lockfile and one set of install rules.
	NotTaken
	// Lockfile is a lockfile of another package manager than its package.json's, which that one
	// neither reads nor writes.
	Lockfile
	// Unpinned is a package.json that names neither pnpm nor bun, at a version, as its packageManager.
	Unpinned
	// Unverified is a pnpm-workspace.yaml that lets pnpm run and pnpm exec install what they find
	// missing - pnpm 11 does by default, from the registry and not through the firewall - or a
	// package.json with no pnpm-workspace.yaml over it to say otherwise.
	Unverified
	// Automatic is a package.json of bun's with no bunfig.toml beside it that keeps bun from fetching
	// what it does not find: it does by default where there is no node_modules, around the firewall.
	Automatic
)

func (f Finding) String() string {
	switch f.Why {
	case NotTaken:
		return fmt.Sprintf("%s:%d: %q: the package manager is the one a package.json here names, pnpm or bun, never npm, npx or yarn: run it with that one (pnpm dlx or bunx for npx), through `go tool sfw` when it fetches", f.File, f.Line, f.Command)
	case Lockfile:
		return fmt.Sprintf("%s: not the lockfile of the package manager its package.json names: `pnpm import`, or bun install, reads it into that one's, and then it goes", f.File)
	case Unpinned:
		return fmt.Sprintf("%s: no \"packageManager\": \"pnpm@<version>\" or \"bun@<version>\": every install of it is to be that one, at the version named here", f.File)
	case Automatic:
		return fmt.Sprintf("%s: bun fetches what it does not find, around the firewall: a bunfig.toml beside it says `auto = \"disable\"` under `[install]`", f.File)
	case Unverified:
		return fmt.Sprintf("%s: pnpm run installs what it finds missing, around the firewall: a pnpm-workspace.yaml beside it or above it says `verifyDepsBeforeRun: error`", f.File)
	default:
		return fmt.Sprintf("%s:%d: %q fetches packages without Socket Firewall: run it as `go tool sfw %s`", f.File, f.Line, f.Command, f.Command)
	}
}

// bun is the package manager, and the command.
const bun = "bun"

// fetching are the subcommands of pnpm and of bun that reach the registry. One that only runs what is
// installed - build, run, test, exec - is left alone.
var fetching = map[string][]string{
	"pnpm": {"install", "i", "add", "update", "up", "upgrade", "dlx", "create", "fetch", "import"},
	bun:    {"install", "i", "add", "a", "update", "upgrade", "x", "create", "c"},
}

// others are the package managers no package.json may name.
var others = []string{"npm", "npx", "yarn"}

// valued are the flags before a subcommand that take the word after them: `pnpm -C dashboard
// install` installs.
var valued = []string{"-C", "--dir", "--prefix", "--cwd", "-F", "--filter", "--workspace"}

// Check is every finding in the files git lists under root - tracked, or untracked and not
// ignored: the commands workflows and composite actions, Taskfiles, shell scripts and Dockerfiles
// run, and the package.json files and lockfiles themselves. A package.json is pnpm's or bun's, as it
// says, and what either fetches it fetches through the firewall, wherever that is written.
func Check(ctx context.Context, root string) ([]Finding, error) {
	out, err := exec.CommandContext(ctx, "git", "-C", root, "ls-files", "--cached", "--others", "--exclude-standard").Output()
	if err != nil {
		return nil, fmt.Errorf("sfw: listing %s: %w", root, err)
	}
	files := strings.Split(strings.TrimSpace(string(out)), "\n")
	t, err := read(root, files)
	if err != nil {
		return nil, err
	}
	var findings []Finding
	for _, rel := range files {
		var found []Finding
		var err error
		switch kind := kindOf(rel); kind {
		case none:
		case lockfile:
			if locks[path.Base(rel)] != cmp.Or(t.managers[path.Dir(rel)], "pnpm") {
				found = []Finding{{File: rel, Command: path.Base(rel), Why: Lockfile}}
			}
		case manifest:
			found, err = t.manifest(rel)
		case workspace:
			found, err = t.workspace(rel)
		default:
			found, err = t.commands(kind, rel)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) { // one deleted is not yet staged
			return nil, fmt.Errorf("sfw: %s: %w", rel, err)
		}
		findings = append(findings, found...)
	}
	return findings, nil
}

// tree is what a repository's files say of who installs it.
type tree struct {
	root       string
	workspaces map[string]bool   // the directories with a pnpm-workspace.yaml
	managers   map[string]string // by the directory of a package.json, what it names
	hasBun     bool              // whether one of them names bun
}

func read(root string, files []string) (tree, error) {
	t := tree{root: root, workspaces: map[string]bool{}, managers: map[string]string{}}
	for _, rel := range files {
		switch kindOf(rel) {
		case workspace:
			t.workspaces[path.Dir(rel)] = true
		case manifest:
			manager, err := managerOf(root, rel)
			if err != nil {
				return tree{}, err
			}
			t.managers[path.Dir(rel)] = manager
			t.hasBun = t.hasBun || manager == bun
		default:
		}
	}
	return t, nil
}

// manifest is the findings of the package.json at rel.
func (t tree) manifest(rel string) ([]Finding, error) {
	if _, err := os.Stat(filepath.Join(t.root, rel)); err != nil {
		return nil, err
	}
	dir, found := path.Dir(rel), Finding{File: rel, Command: path.Base(rel)}
	if t.managers[dir] == bun {
		disabled, err := autoDisabled(filepath.Join(t.root, dir, "bunfig.toml"))
		if err != nil || disabled {
			return nil, err
		}
		found.Why = Automatic
		return []Finding{found}, nil
	}
	var findings []Finding
	if t.managers[dir] == "" {
		found.Why = Unpinned
		findings = append(findings, found)
	}
	if !under(dir, t.workspaces) {
		found.Why = Unverified
		findings = append(findings, found)
	}
	return findings, nil
}

// workspace is the findings of the pnpm-workspace.yaml at rel.
func (t tree) workspace(rel string) ([]Finding, error) {
	raw, err := os.ReadFile(filepath.Join(t.root, rel))
	if err != nil {
		return nil, err
	}
	var ws struct {
		VerifyDepsBeforeRun string `yaml:"verifyDepsBeforeRun"`
	}
	if err := yaml.Unmarshal(raw, &ws); err != nil {
		return nil, err
	}
	if ws.VerifyDepsBeforeRun == "error" {
		return nil, nil
	}
	return []Finding{{File: rel, Command: path.Base(rel), Why: Unverified}}, nil
}

// commands is the findings of the commands the file at rel runs.
func (t tree) commands(k kind, rel string) ([]Finding, error) {
	raw, err := os.ReadFile(filepath.Join(t.root, rel))
	if err != nil {
		return nil, err
	}
	lines, err := commands(k, raw)
	if err != nil {
		return nil, err
	}
	var findings []Finding
	for _, l := range lines {
		for _, cmd := range segments(l.Text) {
			if f, ok := judge(cmd, t.hasBun); ok {
				f.File, f.Line = rel, l.Line
				findings = append(findings, f)
			}
		}
	}
	return findings, nil
}

// managerOf is the package manager the package.json at rel names with a version, pnpm or bun, and
// none when it names neither.
func managerOf(root, rel string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil // deleted, not yet staged
		}
		return "", fmt.Errorf("sfw: %w", err)
	}
	var pkg struct {
		PackageManager string `json:"packageManager"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return "", fmt.Errorf("sfw: %s: %w", rel, err)
	}
	name, version, _ := strings.Cut(pkg.PackageManager, "@")
	if _, taken := fetching[name]; !taken || version == "" {
		return "", nil
	}
	return name, nil
}

// autoDisabled says whether the bunfig.toml at file keeps bun from fetching what it does not find.
func autoDisabled(file string) (bool, error) {
	var bunfig struct {
		Install struct {
			Auto any `toml:"auto"` // a string, or whether to: only "disable" is held to
		} `toml:"install"`
	}
	if _, err := toml.DecodeFile(file, &bunfig); err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("sfw: %s: %w", file, err)
	}
	return bunfig.Install.Auto == "disable", nil
}

// locks are the lockfiles and whose each is. bun.lockb is no one's: it is binary, and nothing that
// reads a lockfile for its versions reads it.
var locks = map[string]string{
	"pnpm-lock.yaml": "pnpm", "bun.lock": bun,
	"bun.lockb": "none", "package-lock.json": "npm", "npm-shrinkwrap.json": "npm", "yarn.lock": "yarn",
}

type kind int

const (
	none kind = iota
	workflow
	taskfile
	script
	manifest
	lockfile
	workspace
)

func kindOf(rel string) kind {
	base := path.Base(rel)
	switch {
	case slices.Contains(strings.Split(rel, "/"), "testdata"):
		return none
	case strings.HasPrefix(rel, ".github/workflows/") && (strings.HasSuffix(rel, ".yml") || strings.HasSuffix(rel, ".yaml")),
		strings.HasPrefix(rel, ".github/actions/") && (base == "action.yml" || base == "action.yaml"):
		return workflow
	case strings.HasPrefix(base, "Taskfile") && (strings.HasSuffix(base, ".yml") || strings.HasSuffix(base, ".yaml")):
		return taskfile
	case strings.HasSuffix(base, ".sh"), strings.HasPrefix(base, "Dockerfile"), strings.HasSuffix(base, ".Dockerfile"):
		return script
	case base == "package.json":
		return manifest
	case base == "pnpm-workspace.yaml":
		return workspace
	case locks[base] != "":
		return lockfile
	}
	return none
}

// under says whether dir, or a directory above it, holds a pnpm-workspace.yaml: pnpm reads the
// nearest one up the tree as the workspace's settings.
func under(dir string, workspaces map[string]bool) bool {
	for {
		if workspaces[dir] {
			return true
		}
		if dir == "." || dir == "/" {
			return false
		}
		dir = path.Dir(dir)
	}
}

// commands is the shell a file runs: a workflow's and a Taskfile's are the strings under run,
// cmd, sh and cmds, and not a description that names a command; a script's is the whole file.
func commands(k kind, raw []byte) ([]shell.Line, error) {
	if k == script {
		return shell.Lines(string(raw), 1), nil
	}
	var doc yaml.Node
	if err := yaml.NewDecoder(bytes.NewReader(raw)).Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil // an empty file runs nothing
		}
		return nil, err
	}
	var out []shell.Line
	var walk func(n *yaml.Node, key string)
	walk = func(n *yaml.Node, key string) {
		switch n.Kind {
		case yaml.DocumentNode:
			for _, c := range n.Content {
				walk(c, key)
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				walk(n.Content[i+1], n.Content[i].Value)
			}
		case yaml.SequenceNode:
			for _, c := range n.Content {
				// A cmds item is a command, or a mapping whose cmd is.
				walk(c, key)
			}
		case yaml.ScalarNode:
			if key == "run" || key == "cmd" || key == "cmds" || key == "sh" {
				first := n.Line
				if n.Style == yaml.LiteralStyle || n.Style == yaml.FoldedStyle {
					first++ // the text starts under the | or the >
				}
				out = append(out, shell.Lines(n.Value, first)...)
			}
		case yaml.AliasNode:
		}
	}
	walk(&doc, "")
	return out, nil
}

// segments is each simple command in a line: what is between &&, ||, ;, |, and inside $( ).
// A Dockerfile's RUN is the shell after it.
func segments(text string) []string {
	text = strings.NewReplacer("$(", "\n", "`", "\n", ")", "\n", "&&", "\n", "||", "\n", ";", "\n", "|", "\n").Replace(text)
	var out []string
	for s := range strings.SplitSeq(text, "\n") {
		s = strings.TrimSpace(s)
		s = strings.TrimSpace(strings.TrimPrefix(s, "RUN "))
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// judge is the finding cmd makes, without where it is written: a package manager no package.json
// here may name, or bun where none does, run through the firewall or not; and a command of pnpm or
// bun that fetches and is not run through it. bun is known by its path too, as node_modules/.bin/bun.
func judge(cmd string, hasBun bool) (Finding, bool) {
	words, wrapped := unwrap(strings.Fields(cmd))
	if len(words) == 0 {
		return Finding{}, false
	}
	said := strings.Join(words, " ")
	ran := words[0]
	if hasBun && path.Base(ran) == bun {
		ran = bun
	}
	switch {
	case slices.Contains(others, ran), !hasBun && (ran == bun || ran == "bunx"):
		return Finding{Command: said, Why: NotTaken}, true
	case !wrapped && (ran == "pnpx" || ran == "bunx" || fetches(ran, words)):
		return Finding{Command: said, Why: Unfirewalled}, true
	}
	return Finding{}, false
}

// unwrap is the command words run, past the variables set for it and what only runs it, and
// whether the firewall is what runs it.
func unwrap(words []string) ([]string, bool) {
	i := slices.IndexFunc(words, func(w string) bool {
		assigns := strings.Contains(w, "=") && !strings.HasPrefix(w, "-")
		return !assigns && w != "exec" && w != "command"
	})
	if i < 0 {
		return nil, false
	}
	words = words[i:]
	for _, firewall := range firewalls {
		if len(words) >= len(firewall) && slices.Equal(words[:len(firewall)], firewall) {
			return words[len(firewall):], true
		}
	}
	return words, false
}

// firewalls are how a command is run through Socket Firewall: the binary itself, this module's
// command, and the command from this repository's own tree.
var firewalls = [][]string{{"sfw"}, {"go", "tool", "sfw"}, {"go", "run", "./cmd/sfw"}}

// fetches says whether words, a command line of manager's, reaches the registry.
func fetches(manager string, words []string) bool {
	for i := 1; i < len(words); i++ {
		w := words[i]
		if slices.Contains(valued, w) {
			i++
			continue
		}
		if strings.HasPrefix(w, "-") {
			continue
		}
		return slices.Contains(fetching[manager], w)
	}
	return false
}
