---
title: sfw
description: pnpm or bun as the one package manager of a package.json, every install through Socket Firewall Free at a pinned binary, and a gate that fails on npm, yarn, or an install that skips the firewall.
---

An `npm install` runs code from strangers: a package's install scripts run the moment it lands,
before any review or test. A compromised release of a popular package is in thousands of
`node_modules` within hours. [Socket Firewall Free](https://docs.socket.dev/docs/socket-firewall-free)
stands between the package manager and the registry and refuses a package Socket has confirmed
as malware before it is downloaded. It needs no account.

`sfw` makes that the only way a spin-stack repository installs packages, with the package manager
its `package.json` names, pnpm or bun:

```sh
sfw pnpm install --frozen-lockfile   # the install, through the firewall; or sfw bun install
sfw check                            # fails on an install that isn't
```

## Running an install through it

`sfw <package manager> <args>...` runs the command through the firewall and exits with its
status. The firewall's binary is pinned by sha256 for each platform (linux and macOS, amd64 and
arm64) in [`cmd/sfw/versions.yaml`](https://github.com/spin-stack/go-tools/blob/main/cmd/sfw/versions.yaml),
which the command embeds. It is downloaded the first time into the user's cache directory and
checked against its pin on every run: Socket doesn't sign the binaries, so the pin is what makes
it the one that was reviewed. A repository gets a newer firewall by moving to a newer go-tools.
The download is tried again when GitHub has a bad moment, as [versions](../versions/#a-server-having-a-bad-moment)
says.

## The gate

`sfw check`, from `task lint`, reads the files git lists and fails on:

| what | where | the fix |
|---|---|---|
| `npm`, `npx`, `yarn`, through the firewall or not, and `bun` where no `package.json` names it | Taskfiles, workflows, shell scripts, Dockerfiles | pnpm or bun: `pnpm dlx` or `bunx` for `npx`, through `sfw` when it fetches |
| a pnpm or bun command that fetches without the firewall: `install`, `add`, `update`, `dlx`, `import`, ..., `pnpx` and `bunx` | the same | `sfw <the command>` |
| `package-lock.json`, `npm-shrinkwrap.json`, `yarn.lock`, `bun.lockb`, and a `bun.lock` or a `pnpm-lock.yaml` that is not its `package.json`'s | anywhere | `pnpm import` or `sfw bun install`, then delete it |
| a `package.json` without `"packageManager"`: `"pnpm@<version>"` or `"bun@<version>"` | anywhere | name it and its version |
| a `package.json` of bun's with no `bunfig.toml` beside it that says `auto = "disable"` under `[install]` | anywhere | say it |
| a `pnpm-workspace.yaml` without `verifyDepsBeforeRun: error`, or a `package.json` of pnpm's with none beside or above it | anywhere | `verifyDepsBeforeRun: error` |

`verifyDepsBeforeRun` is the one that is easy to miss. pnpm 11 checks the dependencies before
`pnpm run` and `pnpm exec`, and installs whatever it finds missing - from the registry, around the
firewall, because nothing wrapped that `pnpm run` in `sfw`. Set to `error`, it fails and
says to run the install instead, which the task does through the firewall.

bun has the same hole elsewhere: with no `node_modules` it fetches what a script imports, as it runs
it. `auto = "disable"` closes it.

One package manager means one lockfile and one set of install rules, `pnpm-workspace.yaml`'s or
`bunfig.toml`'s and `package.json`'s: which dependencies may run scripts, and how old a release must be before it is taken. Commands that
only run what is installed - `pnpm build`, `pnpm run test`, `pnpm exec` - are left alone. Text
that only names a command, like a task's `desc` or a comment, is not a command, and nothing under
`testdata/` is read.

Workflows are held by [taskgate](../taskgate/): every step runs a task, so the install in CI is
the same `task` a developer runs, and goes through the firewall in both places.

```yaml title="Taskfile.yml"
site:
  cmds:
    - sfw pnpm --dir site install --frozen-lockfile
    - pnpm --dir site build
```

## What it does not cover

- **A cache.** A package restored from pnpm's store or a CI cache never reaches the registry, so
  the firewall never sees it. Don't use `setup-node`'s `cache: pnpm` in a workflow that installs.
- **Suspected malware.** Free blocks what Socket has confirmed; what its AI only suspects is a
  warning, printed during the install.
- **Package managers themselves.** `pnpm/action-setup` and `corepack` fetch pnpm without the
  firewall. Pin the action by commit, and pin `packageManager` in `package.json`.
- **Offline.** The firewall asks Socket about each package, so an install needs the network.
