// Package tasks is the tasks every spin-stack repository includes, tasks.yml beside this file, as
// the bytes a release ships: what go-tools' `task` (cmd/task) names in GO_TOOLS_TASKS once the
// release is unpacked, and what versions/gate reads to know which pins those tasks read. It is a
// package, and not a file beside cmd/task, because a test of another repository has to link it.
package tasks

import (
	"cmp"
	_ "embed" // File
	"regexp"
	"strings"
)

// File is tasks.yml, at the version of go-tools that is compiled.
//
//go:embed tasks.yml
var File []byte

// Include is the taskfile a repository's include names to have these tasks: the variable go-tools'
// `task` names the unpacked release's tasks.yml in.
const Include = "{{.GO_TOOLS_TASKS}}"

// Fallback is the taskfile a repository's include names for an empty GO_TOOLS_TASKS, which is what
// Task's own binary leaves it. An include whose taskfile is the empty string names the including
// directory itself, so the root Taskfile included itself and Task's own binary answered every
// command - `--list` included - with "include cycle detected". The include is `optional: true`
// where the repository has no such file, so Task skips it and runs everything else; a repository
// that commits one there has it say which binary carries these tasks. Nothing writes the file:
// a repository whose tree has it put it there.
const Fallback = ".go-tools/tasks.yml"

// Line is the include's taskfile as go-tools documents it: the variable, and the taskfile to fall
// back to where it is empty. The pipe is inside the braces - it is one template expression, not the
// variable followed by text - and the path is in backticks, which need no escape in either kind of
// YAML quotes. TestTheDocumentedLineIsOneNamesReads holds it to what Names reads.
const Line = "{{.GO_TOOLS_TASKS | default `" + Fallback + "`}}"

// withFallback is an include's taskfile that names GO_TOOLS_TASKS with a Fallback, whitespace taken
// out as Names compares it. The quoting is the Go template's, so " or `: YAML's own quotes are
// either kind, and a repository that formats its YAML with Biome writes the outer ones double, so a
// path in backticks is the one spelling that needs no escape either way.
var withFallback = regexp.MustCompile(`^\{\{\.GO_TOOLS_TASKS\|default(?:"([^"]+)"|` + "`([^`]+)`" + `)\}\}$`)

// Names is whether an include's taskfile names these tasks, and the taskfile it falls back to for an
// empty GO_TOOLS_TASKS ("" when it names none). want is what the taskfile is compared with - Include,
// and in go-tools itself the tree's own file - and the fallback is read only for Include: a
// repository that includes a file of its own names that file, whatever follows it.
//
// One function, because two things read the line and both must read it the same: taskgate's
// `common:include` rule, and the versions gate, which counts what the common tasks read as pins the
// repository uses. A gate that stopped recognising the include would fail the repository for an
// entry nothing reads.
func Names(taskfile, want string) (names bool, fallback string) {
	taskfile = strings.Join(strings.Fields(taskfile), "")
	if taskfile == want {
		return true, ""
	}
	if want != Include {
		return false, ""
	}
	m := withFallback.FindStringSubmatch(taskfile)
	if m == nil {
		return false, ""
	}
	return true, cmp.Or(m[1], m[2])
}
