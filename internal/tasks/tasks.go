// Package tasks is the tasks every spin-stack repository includes, tasks.yml beside this file, as
// the bytes a release ships: what go-tools' `task` (cmd/task) names in GO_TOOLS_TASKS once the
// release is unpacked, and what versions/gate reads to know which pins those tasks read. It is a
// package, and not a file beside cmd/task, because a test of another repository has to link it.
package tasks

import _ "embed" // File

// File is tasks.yml, at the version of go-tools that is compiled.
//
//go:embed tasks.yml
var File []byte

// Fallback is the taskfile a repository's include names for an empty GO_TOOLS_TASKS, which is what
// Task's own binary leaves it. An include whose taskfile is the empty string names the including
// directory itself, so the root Taskfile included itself and Task's own binary answered every
// command - `--list` included - with "include cycle detected". The include is `optional: true`
// where the repository has no such file, so Task skips it and runs everything else; a repository
// that commits one there has it say which binary carries these tasks. Nothing writes the file:
// a repository whose tree has it put it there.
const Fallback = ".go-tools/tasks.yml"
