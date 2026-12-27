---
title: proven
description: Asks GitHub what CI already proved about a commit - which run answers for its tree, what a run on main is of, whether a release may be made, how long each test took, which failed tests are flaky, what every test answered - and writes the answer where the workflow reads it.
---

A workflow that decides something from what GitHub says - which commit to diff against, whether
the lanes already ran on these bytes, whether a commit may be released - is a function over runs
and commits. Written in a shell step it has no test but the run itself, and the run on main is the
one place a wrong answer costs the most: a base chosen two days back made `mutate` diff 332
commits, the lane timed out, and nothing on main could pass again until somebody read the script.
`proven` is those functions in Go, with their tables, and one small client for the API.

```sh
proven tree|base|release|times|flakes|tests [flags]
```

Every command takes the repository from `-repo` or `$GITHUB_REPOSITORY`, the commit from `-sha`
or `$GITHUB_SHA` or `HEAD`, the token from `$GH_TOKEN` or `$GITHUB_TOKEN`, and the API from
`$GITHUB_API_URL`. The gate is `-workflow`, `ci.yml` unless told otherwise, and only its runs on
a schedule or a dispatch answer for a tree (`-events`). What a workflow reads next goes to
`$GITHUB_OUTPUT`, and to stdout outside one.

## A run's answer is a tree's

A pull request's head, rebased onto a main that did not move, merges as a commit with the same
tree: the same bytes, another sha. The lanes that passed on the head passed on the merge, and do
not need an hour to say so again. So every answer here is found by tree: a run on the commit
itself, or on any commit with its tree, the newest that finished first. A cancelled run finished
nothing and answers for nothing; a run still going is not an answer yet, and `release` waits for it.

A commit's tree comes from the clone when the clone has it, which is free, and from the API when
it does not - a pull request's head is nowhere in a checkout of main.

## tree

```yaml title=".github/workflows/kvm.yml"
- id: proven
  env:
    GH_TOKEN: ${{ github.token }}
  run: task kvm:proven   # proven tree
```

`proven=true` when the gate passed on the commit's tree, `proven=false` when it did not or never
finished on it; a job that `needs` this one runs only the lanes that run did not. The step passes
either way: the answer is the output, not the exit code.

A gate that runs only the lanes a change can reach still passes, and its pass is no proof of the
lanes it left out. `-ran e2e-verify,e2e-suites` asks for them: the run that answers proves the
tree only when it ran a job whose name starts with each, and every such job succeeded - one left
out, skipped or failed makes the answer `proven=false`, and its line names the lane it lacked.

A pass that ran fewer lanes is passed over for an older run on the same tree, because a pass can
point elsewhere: a gate on main skips every lane when another run already passed on its tree, and
still concludes success. The answer is the newest run that failed or ran them all; only when no
run on the tree did is it the newest pass, refused for the lane it left out. `release`, `tests`
and `base` take `-ran` the same way, and `base` then takes no pass that left a lane out as main's
proof.

## base

```yaml title=".github/workflows/ci.yml"
- id: proven
  env:
    GH_TOKEN: ${{ github.token }}
    GITHUB_REF: ${{ github.ref }}
  run: task ci:base      # proven base
```

What a run on main is of. The newest of main's commits (`-depth` of them, first-parent) that a
passed run ran on - by sha, or by tree - is the base: `proven=true` when it is main's head, since
nothing new is left to run, else `base=<commit>`, the diff `mutate` is asked to break and the
tests a change reaches are found against. When no commit of main has a run among the last
`-limit`, the base is the commit before. A run on another branch (`-ref` not `-main`'s) is of that
branch against main: `base=origin/main`.

By tree and not by main's own runs: asked only of runs on main, the base was the last of them
that passed, and every one that failed since kept it there, while every commit between had passed
on its pull request's branch as the same tree.

## release

```yaml title=".github/workflows/release.yml"
- env:
    GH_TOKEN: ${{ github.token }}
    GH_DISPATCH_TOKEN: ${{ steps.app.outputs.token }}
  run: task release:green   # proven release -wait 3h -rerun 10m
```

Refuses (exits 1) a commit the gate did not pass on, by tree, and a commit the lanes that run on
every push to main (`-also`, `kvm.yml`; empty asks only the gate) did not pass on, by sha: their
newest run on it that was not cancelled, since a re-run replaces a conclusion. Each answer is a
line, the refusals as `::error::` for the job's log. `-ran` is
`tree`'s: a pass that left one of its lanes out is refused as a release's proof. A release that is
allowed writes `sha=<the commit released>`, which the rest of the workflow builds, attests and
tags: with `-newest` that is not always the commit asked about.

`-newest 20` releases a commit that is proven already rather than waiting for one that is not. A
release is dispatched minutes after a merge, on a head no lane has started on, and then waits out
a whole run of every lane for what the commit behind it was told an hour ago. That commit is main
too, and tested. The last 20 commits of main from `-sha`, first-parent, are asked about in turn,
newest first, and the first whose gates all passed is what is released: its line names it and its
runs, and `sha=<it>` is the commit the rest of the workflow builds, attests and tags. Nothing is
dispatched there, and the gate's runs are asked for once however far it walks, because a run
answers by tree. With none of them passed, the release is asked of `-sha` as it was, below. `0`,
the default, asks about `-sha` alone.

`-wait 2h` waits for the answers a release is missing instead of refusing for them, and makes those
that are not on their way. A run still going is waited for: the gate's on the commit's tree, `-also`'s
on the commit. A run cancelled before it answered is run again, on the commit it was of, as often as
that happens. A workflow with neither - never run there, or the gate's pass left a lane out - is
dispatched on `-main`, once. The verdict is asked again every 30 seconds until each of those runs is
over, or the wait is up. A run that failed is never asked for again: running it until it passes would
hide what it found, so a failure refuses as it did. The job needs `actions: write` to dispatch and to
run again.

Every ask of the API, in every subcommand, is asked again when the API does not answer it, as
[versions](../versions/#a-server-having-a-bad-moment) asks a download again: a 500, 502, 503 or
504, a 408, a 429 or no response, up to five times in about a minute, each wait said on stderr. GitHub's API answers
502 for an ask it answers a minute later, and one is no reason to fail a run or refuse a release.
What outlasts that stops the command with what the API said. A 4xx stops it at once, and a run is
asked for once whatever was answered: an ask with no answer may have started it. A commit's tree is
asked for once too, since a wait asks after the same runs every 30 seconds.

`GH_DISPATCH_TOKEN` is what a run is dispatched and run again with, `GH_TOKEN`'s when unset. GitHub sends no
`workflow_run` for a run `GITHUB_TOKEN` started, so a workflow that re-runs what lost its spot
machine never hears that run end: given a GitHub App's token, it does. That token lives an hour,
and the wait is longer, so every ask after the dispatch is `GH_TOKEN`'s, the job's own.

`-rerun 10m` gives a run the release waited on, and that then failed, that long to start its next
attempt - the re-run of the jobs that lost their machine - before the release is refused; its next
attempt is then the answer. A failure there already at the first ask refuses as before: nothing
was waited on.

## times

```yaml title=".github/workflows/ci.yml"
- id: times
  env:
    GH_TOKEN: ${{ github.token }}
  run: task ci:times     # proven times
```

`times=<lines>`, each `<seconds> <test>` as `go test` printed them in the logs of the jobs whose
names start with `-jobs` (`e2e-verify`), from the newest run that passed and logged any - a run
proven by another ran no lane. A split of the tests over machines reads it, so the shards are even
by measured time rather than by count; with none, it splits by name.

## tests

```yaml title=".github/workflows/release.yml"
- env:
    GH_TOKEN: ${{ github.token }}
  run: task release:evidence   # proven tests -out dist/evidence.json
```

Every test the runs that answer for the commit logged, as one JSON document: the gate's run on
the commit's tree, as `tree` finds it, and the newest finished run of `-also` on the commit, as
`release` reads it. `runs` is those runs - workflow, id, URL, conclusion and the commit each was
of - and `tests` is each test's answer in each job: `name` (a Go test's, or a Playwright test's
own title under its describe, with its `spec`), `passed`, `seconds`, and the `workflow`, `run`,
`job` and `jobUrl` that ran it, with the labels the job asked of its `runner`. `measures` is
every number a test logged for the record - a line `measure <name>=<value>`, the unit in the
name, as a lane's measuring test prints what it timed - each with the same job and runner, so a
figure is read beside the machine it was measured on. A job whose log
the API no longer holds says nothing. The record is what a release publishes beside its files,
for a reader with no access to the repository: which test ran, where, and what it answered -
`-out` names the file, and without it the document is stdout.

## flakes

A test that failed and did not fail on another run of the same tree is a flake by definition: the
same bytes, another answer. One that failed on runs in a row was the code, broken then. The
difference is what a rerun answers and what it does not, and reading it off the last few days'
runs by hand is where a flake stays a rumour.

```sh
proven flakes -limit 100          # the last 100 runs of ci.yml, and of -also (kvm.yml)
```

For every run that failed, the tests its kept logs say failed: the run's artifacts first - a
lane's logs, which a fleet keeps only when the lane failed - and, when it kept none, its failed
jobs' logs. Each failed test is then judged, by its trees and then along each branch's runs:

- **flaky**: another finished run on a tree it failed on did not fail it;
- **intermittent**: along one branch it failed, did not on a later or earlier run, and failed
  again - on and off across commits;
- **red**: it failed on finished runs in a row, nothing in between where it did not;
- **once**: one failure and no other run of its tree to tell; a rerun of the commit would.

```text
| test | failed | of runs | branches | verdict |
| --- | --- | --- | --- | --- |
| kvm.yml: TestWhereQemuLaunchGoes | 4 ([398](...) [371](...) [363](...) [362](...)) | 200 | main | intermittent: on and off along its branch |
| kvm.yml: TestAnImageRewrittenInTheBucketIsNotCloned | 5 ([403](...) [402](...) [401](...) [400](...) [399](...)) | 200 | main | red: failed on runs in a row |
| ci.yml: TestTheConnectionsHeldOpenAreMeasured | 1 ([408](...)) | 200 | hack/e2ehosts | flaky: did not fail on another run of the same tree |
flaky more than once, for hack/quarantine.txt or a fix: kvm.yml: TestWhereQemuLaunchGoes
```

The table goes to the run's summary when there is one. A cancelled run finished nothing and says
nothing; a failed run whose logs are gone says nothing either, and counts for a test only when it
passed. Run it on a schedule beside the gate, so the list is read where the reruns are paid for.
