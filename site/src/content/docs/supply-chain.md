---
title: Provenance and SBOMs
description: SLSA provenance and CycloneDX SBOMs from what a build read, a gate that fails on a workflow that publishes without attesting, and Sigstore's trusted root embedded for offline verification.
---

Four pieces, used together by the spin-stack release workflows: one says what a release was built
from, one says what is inside it, one makes sure nothing is published without both, and one lets a
verifier check the signatures without reaching the network.

## provenance: what it was built from

```sh
provenance -version <release> -out provenance.json
cosign attest-blob --type slsaprovenance1 --predicate provenance.json <files>
```

Run in a GitHub Actions workflow, it writes the [SLSA v1](https://slsa.dev/spec/v1.0/provenance)
provenance predicate of that run: the workflow at its ref is the builder, and the inputs are the
repository at its commit plus every pin in [versions.yaml](../versions/) (`-versions` names another
file). There is no timestamp in it, so the same run gives the same bytes. Package `provenance` does the same for a build that adds
inputs of its own (`Build`'s extra).

The commit it says the repository was at is the run's own, `$GITHUB_SHA`. `-commit` names another:
a release cut from the newest commit of main its gates passed on
([`proven release -newest`](../proven/#release)) is built from a commit that is not the head the
run was dispatched on, and GitHub refuses a step that sets `GITHUB_SHA` in its env. Only that
first input moves with it; the workflow at its ref is still what signed.

## sbom: what is inside

```sh
sbom <kind> -name <subject> -version <v> -out <file> ...
```

`sbom` writes a CycloneDX 1.6 SBOM from what a build actually read:

| kind | from |
|---|---|
| `go` | the build info of Go binaries |
| `apko` | an `apko.lock.json` |
| `dpkg` | a `<package> <version> <arch>` listing; `-distro` the distribution it is (`ubuntu`) |
| `apk` | an apk database; `-distro` the distribution it is, `-only` what is shipped, the rest is formulation |
| `pnpm` | a lockfile's runtime dependencies |
| `pins` | `versions.yaml` entries (`-versions` names another file); `-patches <name>=<dir>` says that entry was built with dir's `*.patch` applied |
| `file` | one file, by its hash |

`sbom merge -subject <file>` nests SBOMs under the file they describe. `sbom check` fails on a
component with no version, Go's `(devel)`, or neither a package URL nor a hash. The same inputs
give the same bytes: components are sorted, the serial number is the subject's, and the time is
`SOURCE_DATE_EPOCH`.

## attestgate: nothing published unattested

A test, like the [versions gate](../versions/#the-gate), that reads the repository's workflows and
fails on a step that publishes without a step before it, in the same job, that attests:

- **publishing** is a release action, `oras push`, `gh release upload`, `docker push`,
  `aws s3 cp`, or a task named in `UploadTasks`;
- **attesting** is `cosign attest-blob --type slsaprovenance1`, or a task in `AttestTasks`, run
  unconditionally and with `id-token: write`.

A name in either list with a space in it is a command of the repository's own, matched by its words
wherever a step runs it: `"spin-os image publish"` is a step that runs `spin-os image publish ...`,
as taskgate's `-command` lets a step be the repository's command rather than a task.

`RequireSBOM` also demands a `cosign attest-blob --type cyclonedx`. `NotPublished` excuses a step by
`<file>/<job>/<step>` with its reason, and an excuse that matches nothing fails. `MainOnly` holds
release workflows to no push trigger and every job on `refs/heads/main`.

A workflow can't say which files a glob matched, so the step right before an upload checks the
directory itself, with the `attestgate` command:

```sh
attestgate files -require provenance -except checksums.txt dist/
```

It fails on a file with no `<file>.provenance.sigstore.json` beside it.

## trustroot: verifying offline

`trustroot.Load()` returns Sigstore's trusted root - the Fulcio authorities, Rekor logs, CT logs and
timestamp authorities a bundle is checked against - embedded exactly as TUF served it. A signature
is verified with nothing reached over the network.

Every repository gets the same root through its go-tools version. Renewing it is
`go run ./cmd/trustroot -write` here, a commit, and a go-tools bump there. `trustroot -check`
fails when TUF serves anything else, byte for byte; it needs the network, and this repository's
`task lint` runs it.

## sigcheck: who signed it

`sigcheck.Workflows(ref, workflows...)` is a policy that takes a Sigstore bundle only when it is a
keyless signature over exactly the bytes asked about, by one of those GitHub Actions workflow files
at exactly that ref, under `trustroot`'s root. There are no patterns: another branch, a pull
request's merge ref or another workflow of the same repository does not pass.

The certificate's key has to be ECDSA P-384: a workflow signs with
`cosign sign-blob --signing-algorithm=ecdsa-sha2-384-nistp384`, which Sigstore's public Fulcio
certifies. cosign's default, P-256, is refused, and so is a bundle with an Ed25519, RSA or other
ECDSA key, before Sigstore's library verifies it, so a library bug with one of those keys, such as
the Ed25519 small-order bug (GHSA-2j42-fv92-333f), does not reach a check made with `sigcheck`.
A repository that verifies with Sigstore's library itself calls `sigcheck.P384` before it does.

A P-384 signature is made over the bytes' SHA-384, so that is the digest a check is given:

```go
policy, err := sigcheck.Workflows("refs/heads/main",
	"https://github.com/spin-stack/ami/.github/workflows/release.yml")
err = policy.Check(bundle, sha512.Sum384(statement)) // nil only for that workflow on main, over these bytes
```

## catalog: which images a release boots

The Spin OS image catalog is public data on spin-terraform-aws's `catalog` branch:
`releases/<release>.json` has each role's builds by revision - the PCRs an instance measures, the
signed statement of them, the image in each region - and `channels/<channel>.json` names a release.

Nothing in it is believed for where it is. `catalog.Verify` answers a release's builds only when
each build's statement is signed by spin-stack/ami's release workflow and says the PCRs the entry
says, takes a revocation only as a signed statement, and refuses the whole file on anything else.
`catalog.VerifyChannel` answers the release a signed channel statement names. Those PCRs are what
an installation's KMS policy and its hosts' joins are held to, so a catalog someone else edited
opens nothing.
