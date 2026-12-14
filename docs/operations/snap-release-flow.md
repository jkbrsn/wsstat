# Snap release flow

_Last updated: 2026-12-11_

How the `wsstat` snap gets built, uploaded, and promoted.

## Summary

Snap revisions are produced **only by the `Manual Release` GitHub Actions workflow**
(`.github/workflows/release.yml`), never automatically on `main` pushes. Each release
uploads one revision per architecture (`amd64`, `arm64`) to the store and releases each
to `latest/edge`. Promotion to `beta`, `candidate`, and `stable` is done by hand from the
Snapcraft web UI.

## Why it works this way

The Snapcraft build service's linked-repo feature auto-builds on **every push to the
tracked branch** and serializes builds, so a `main` merge would cancel an in-flight
release build. There is no "tags only" option in that dashboard, we therefore
**disconnected the linked repo** and now drive builds from CI instead, gated on an
intentional release.

If you ever see stray edge revisions labelled `vX.Y.Z-N-g<sha>` appearing outside a
release run, the linked repo has been reconnected and you might consider disconnecting
it again (snap dashboard → Builds → "Disconnect repo").

## Prerequisite (one-time setup)

- [ ] **Add the `SNAPCRAFT_STORE_CREDENTIALS` GitHub Actions secret**
      (repo → Settings → Secrets and variables → Actions). Generate the value with:

      snapcraft export-login --snaps wsstat --channels edge --acls package_upload -

      Scoped to upload + edge only (cannot promote to stable). Rotate periodically, or
      add `--expires YYYY-MM-DD`. If missing or expired, the `snap` job fails loudly
      while the GitHub release itself still succeeds.

## Pipeline

1. Bump `VERSION` and merge to `main`.
2. Trigger the `Manual Release` workflow (`workflow_dispatch`), optionally ticking
   _prerelease_ to cut an `-rc.N` tag.
3. The workflow tests, lints, creates or reuses the remote release tag, generates
   the changelog, and publishes the GitHub Release.
4. The `snap` job runs once per architecture (a matrix: `amd64` on `ubuntu-24.04`,
   `arm64` on `ubuntu-24.04-arm`). Each leg checks out that release tag, runs
   `snapcore/action-build` (a native build of the platform matching the runner), then
   `snapcore/action-publish` with `release: edge`. The legs are independent: one
   failing does not cancel the other.
5. The new revisions (one per architecture, same version) land on `latest/edge` and
   appear under "Revisions available to release" in the web UI.

## Promotion (manual)

Snap dashboard → **Releases**. The revisions list is shared store state, independent of
how a revision was built. Drag (or use the Release button on) the new revision up to
`candidate`/`stable` when you're satisfied with it. Promote the `amd64` and `arm64`
revisions of a release together so the channels stay in step across architectures.

## Configuration

- **Store credentials:** repo secret `SNAPCRAFT_STORE_CREDENTIALS` — see
  [Prerequisite](#prerequisite-one-time-setup). Promotion uses your own dashboard
  session, so CI never needs rights beyond upload + edge.
- **Version label:** `snap/snapcraft.yaml`'s `override-pull` runs
  `git describe --tags --abbrev=7`. The `snap` job checks out the release tag first so
  the revision reads as the clean tag rather than a `-N-g<sha>` describe from a later
  commit. This is why the job needs `fetch-depth: 0`. The leading `v` is stripped (e.g.
  `2.2.1`), matching the release binaries.
- **Architectures:** `snap/snapcraft.yaml` declares one `platforms` entry per
  architecture, each built natively. The `go-deps` part picks its Go tarball with
  `on <arch>` grammar (one URL and one `source-checksum` per architecture, the SHA-256
  from https://go.dev/dl/); `scripts/check-go-version.sh` checks every tarball against
  go.mod's toolchain and requires each checksum line to name its tarball
  (`# go<version>.linux-<arch>.tar.gz`), so a bump that leaves an old hash fails CI.
  Adding an architecture means a new `platforms` entry, a new tarball and checksum line,
  and a new matrix leg in the `snap` job.
