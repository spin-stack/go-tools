---
title: growth
description: Fails when a branch leaves an area of the tree with more lines than main has, unless one of its commits says by how many and why, in a Grows trailer.
---

Most changes grow something, and a tree that only grows is one nobody decided to grow. spin went
from 480k to 776k lines in the 60 days to 2026-12-11. `growth` makes each growth a decision a
commit states: an area of the tree that ends the branch with more lines than main has fails, unless
one of the branch's commits ends with a trailer that answers for it:

```text
Grows: cmd code 320 the CLI gets `spin logs`
```

```sh
growth [-base origin/main] [-areas cmd,internal/runner,internal] [-ext .go]
       [-tests REGEXP] [-generated REGEXP] [-summary FILE]
```

The diff is from where the branch left `-base` (their merge base) to `HEAD`, so what main gained
since is not the branch's. A move inside an area is no growth, and one between areas is.

## Areas

An area is one of the directories `-areas` names, separated by commas, a file being in the longest
one that holds it: with `internal/runner,internal`, `internal/runner/vmm/a.go` is
`internal/runner`'s and `internal/runnerx/a.go` is `internal`'s. A file in none is in `other`.
Each area is counted twice, as code and as tests, and what one deletes pays for nothing in another:
code cut by ten and tests grown by ten is tests grown by ten.

What counts:

- `-ext`: the extensions whose lines are counted, separated by commas; `.go` by default.
- `-tests`: what a test's path matches, `_test\.go$|(^|/)testdata/` by default.
- `-generated`: what a generated file's path matches, left out; nothing by default.

They are the repository's, given in its Taskfile: spin counts its dashboard's TypeScript too and
leaves its mocks out.

```yaml title="Taskfile.yml"
lint:growth:
  cmds:
    - >-
      growth -base origin/main -summary "${GITHUB_STEP_SUMMARY:-}"
      -areas internal/controlplane,internal/runner,internal,cmd,dashboard,hack
      -ext .go,.ts,.tsx
      -tests '_test\.go$|\.(test|spec)\.tsx?$|(^|/)(e2e|testdata)/'
      -generated '(^|/)mock_[^/]*_test\.go$|\.gen\.ts$'
```

## The trailer

`Grows: <area> <code|tests> <lines> <why>`, where the area is one `-areas` names or `other`. The
number is the most the area may grow by; several trailers for one area add up, across commits. A
trailer with no reason, no such area or a number that is not one fails the run, as a gate that
could not tell.

When the branch grows, growth prints the trailers it needs, with `<why>` for the reason:

```text
growth: 43 lines of .go .ts .tsx, +3 since origin/main
  cmd code +3

Delete as much as is added, or end a commit's message with:

Grows: cmd code 3 <why>
```

A pushed branch takes them in its next commit, or in one made with `git commit --allow-empty`.

`-summary` appends the same report to a workflow job's summary file, `GITHUB_STEP_SUMMARY`'s.

The exit status is 1 when an area grew past what the branch says, 2 when it could not tell: the
base is not in the clone (a workflow's checkout needs `fetch-depth: 0`), a trailer cannot be read,
or a flag is wrong.
