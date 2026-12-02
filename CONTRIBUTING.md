# Contributing

Thank you for helping. This runner protects other people's data, so the bar is: tested, small, and boring.

## Before you start

- Open an issue first for anything beyond a small fix. A change that touches `contract/` must be agreed in Brewless's `brewless/app` first, because the contract there is the source of truth (see [contract/README.md](contract/README.md)).
- Security problems: do **not** open an issue. See [SECURITY.md](SECURITY.md).

## Working on it

- Go (the version in `go.mod`), plus Docker or Podman for the integration tests.
- `go test ./...` runs the unit tests and the contract schema checks. They need no services.
- `scripts/it.sh` starts MinIO (with Object Lock), PostgreSQL 15–18 with pgvector and MariaDB 11, and runs `test/integration` in a container with restic, rclone, the database clients and FUSE.
- `golangci-lint run` must be clean (configuration in `.golangci.yml`).

## Rules the code keeps

- **No secret in an argument, a file on disk or a report.** Tools get credentials through their environment. Every message that can reach a log or a report passes the scrubber (`internal/scrub`). A new path for text out of the runner needs a case in the no-secrets tests.
- **Retention safety rules** (README, contract "Retention and maintenance") are not negotiable. A change near `forget`, `prune` or `copy` needs a test that shows the rules still hold.
- **The runner deletes nothing in a repository outside `locks/` and `.brewless-test/`.** `backup`, `run` and `restic copy` run with a key that may delete only there, and that may write in the state bucket only `status.json`, `runs/`, `kit/` and `handover/`; everything that deletes or replaces repository files (`forget`, `prune`, `restic tag`, `restic key remove`) belongs in `maintain`, which runs as the prune identity. `TestRunnerDeletesOnlyLocks` (run by `scripts/it.sh`, which gives the MinIO user `bbit-runner` that policy) must stay green; a new runner command or request kind goes into it.
- **Every document the runner writes is checked against `contract/schemas`** in a test.
- **Backward compatibility:** a release reads every older layout (`docs/layout.md`). If you change the layout, raise `layout` and add a fixture.
- **restic and rclone stay unmodified binaries**, pinned in `build/tools.lock` by version and SHA-256, and checked against their signed `SHA256SUMS`. Updating them means updating both values and the licences in `licenses/` if they changed.
- Dependencies: as few as possible. A new Go module needs a reason in the pull request.

## Commits and pull requests

- Conventional commit messages (`feat:`, `fix:`, `docs:`, `test:`, `ci:`, `chore:`), in English, saying what changed and why.
- One concern per pull request, with its tests. CI (lint, unit, integration, reproducible build, image size and start-up, grype) must be green.
- By contributing you agree that your contribution is licensed under the Apache License 2.0.

## Releases

Maintainers tag `vX.Y.Z` (SemVer). The release workflow builds reproducible binaries and the multi-arch image, signs both with cosign (keyless), and publishes SBOMs and SLSA provenance. It also adds the release's fixture repository in a follow-up commit.
