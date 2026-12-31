# go-tools

[![CI](https://github.com/spin-stack/go-tools/actions/workflows/ci.yml/badge.svg)](https://github.com/spin-stack/go-tools/actions/workflows/ci.yml)

Checks for what a green build doesn't prove. Small Go tools the spin-stack repositories run at
their latest release, pinned in no `go.mod`; each fails CI with a specific finding and says how to
resolve it.

**Documentation: <https://spin-stack.github.io/go-tools/>**

| tool | what it catches |
|---|---|
| [`mutate`](https://spin-stack.github.io/go-tools/mutate/) | code your change touched that no test checks, even at 100% coverage: it breaks the code one small edit at a time and fails when the tests still pass |
| [`coverfloor`](https://spin-stack.github.io/go-tools/coverfloor/) | coverage below a floor, of the code CI can run: what `mutate-lane` marks is left out, and the share is compared unrounded |
| [`testquality`](https://spin-stack.github.io/go-tools/testquality/) | tests that cannot fail, tests skipped unconditionally, and tests that sleep a second or more where a condition should be waited for |
| [`ctxlife`](https://spin-stack.github.io/go-tools/ctxlife/) | goroutines that use their caller's context and outlive the call |
| [`refs`](https://spin-stack.github.io/go-tools/refs/) | paths, tasks and packages that AGENTS.md or CLAUDE.md names and the tree no longer has |
| [`vulngate`](https://spin-stack.github.io/go-tools/vulngate/) | vulnerabilities the code calls and that have a fix |
| [`versions`](https://spin-stack.github.io/go-tools/versions/) | pins written outside `versions.yaml`, and pins behind their upstream |
| [`sfw`](https://spin-stack.github.io/go-tools/sfw/) | npm, npx or yarn, and a pnpm or bun install that does not go through Socket Firewall |
| [`taskgate`](https://spin-stack.github.io/go-tools/taskgate/) | a workflow step that is not one `task`, or names one the Taskfile does not have, a task that holds a program rather than a few commands, and a script a task runs that decides anything - so CI and a developer run the same thing, and what decides is Go with a test |
| [`testidentity`](https://spin-stack.github.io/go-tools/testidentity/) | a commit of the branch whose author or committer is a test's - an address at a domain reserved for testing, or one the tree's tests spell - which a test that wrote git's author into the checkout leaves on every commit after it |
| [`growth`](https://spin-stack.github.io/go-tools/growth/) | a branch that leaves an area of the tree - a directory the repository names, its code and its tests apart - with more lines than main has, and no commit of it saying by how many and why in a `Grows:` trailer |
| [`deadgate`](https://spin-stack.github.io/go-tools/deadgate/) | a function the binaries link and never call, or a package none imports, that neither the allowlist nor the pending list explains - and an entry in either that explains nothing |
| [`linkweight`](https://spin-stack.github.io/go-tools/linkweight/) | what each binary links and why: the bytes every module puts in it, the function that stops the linker dropping unused methods, the import whose cut drops the most, and a capability - exec, listen, mount, setuid - no line of the allowlist explains |
| [`proven`](https://spin-stack.github.io/go-tools/proven/) | what CI already proved about a commit, by its tree: the run that answers for it, what a run on main is of, whether it may be released, each test's time, which failed tests are flaky |
| [`exposure`](https://spin-stack.github.io/go-tools/exposure/) | what a repository would show if made public: secrets and private values in every ref's commits, pull request heads included, and in its issues, comments and releases |
| [`planguard`](https://spin-stack.github.io/go-tools/planguard/) | an OpenTofu plan that takes something away - a delete, a replacement, a forget - which an installation applying on a schedule leaves to a person, and applies the rest |
| [`task`](https://spin-stack.github.io/go-tools/start/) | not a check: Task at the version `versions.yaml` pins, with every other go-tools command on its `PATH`, the tools at their latest release - both downloaded as binaries; installed once (`go install`, or the action at this repository's root in a workflow), and in no repository's `go.mod`, so no release of go-tools is a pull request anywhere |
| [the common tasks](https://spin-stack.github.io/go-tools/tasks/) | not a check: `versions`, `bump`, `release`, `lint:workflows` and `consumers`, written once and included by every repository's Taskfile from the release `task` unpacks - the same names, arguments and meaning in each |
| [`release`](https://spin-stack.github.io/go-tools/release/) | not a check: the name of a repository's next release, `v<YYYYMMDD>.<NN>`, and a refusal for a commit already released |
| [`consumers`](https://spin-stack.github.io/go-tools/consumers/) | not a check: which commit of a repository each place that copies from it is on, whether its copies are that commit's, and whether its npm packages are the ones pinned there |
| [`gencache`](https://spin-stack.github.io/go-tools/gencache/) | not a check: `go generate` with each mockgen directive answered from a cache when nothing its mock is made from has changed |
| [`ghatrace`](https://spin-stack.github.io/go-tools/ghatrace/) | not a check: where a GitHub Actions run's time went - the critical path, each job's wait for a runner, its steps and the spans inside them, and whether each worked or waited - as the run's summary, an HTML page and a Perfetto trace, with nothing hosted |
| [`provenance`, `sbom`, `sign`, `attestgate`, `trustroot`, `sigcheck`, `catalog`](https://spin-stack.github.io/go-tools/supply-chain/) | releases published without SLSA provenance or an SBOM; a signature that is not ECDSA P-384, or by any workflow but the one named; a Spin OS image catalog its release did not sign. `sign` is what makes those signatures and attestations, keyless, on Sigstore's public instance |

```sh
go install github.com/spin-stack/go-tools/cmd/task@latest   # once; in a workflow, uses: spin-stack/go-tools
task mutate                                                 # a task that runs `mutate -base origin/main`
```

[Getting started](https://spin-stack.github.io/go-tools/start/) has the `versions.yaml` entry.

`versions`, `versions/upstream`, `versions/gate`, `provenance`, `attestgate`, `sbom`, `ghatrace`, `sign`, `sigcheck`,
`catalog`, `consumers` and `trustroot` are also packages another repository imports; the rest is `internal/`.

## Working here

```
task test      # the Go tests, under the race detector, held to a coverage floor
task lint      # golangci-lint with spin's rules, and this repository's own gates run on itself
task mutate    # break what the change against BASE (origin/main) touched, and ask the tests
task site      # the documentation site (site/), built
```

`versions`, `bump`, `release`, `lint:workflows` and `consumers` are `internal/tasks/tasks.yml`'s, the
file every repository includes: this one includes its tree's copy, with its tree's commands.

The site is Astro Starlight under `site/`, styled as [spin-stack/website](https://github.com/spin-stack/website),
and published to GitHub Pages from `main`. The example on its mutate page is
`cmd/mutate/testdata/example`, which `TestTheExampleTheSiteShows` runs on every CI run.

## License

Apache License 2.0. See [LICENSE](LICENSE).
