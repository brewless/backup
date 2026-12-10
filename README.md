# brewless-backup

Backups of an application's databases, buckets and configuration into buckets **you** own, encrypted with keys **you** hold. The same binary restores without Brewless.

`brewless-backup` is the runner behind [Brewless](https://brewless.eu) Backup & Disaster Recovery. It runs as a Scaleway Serverless Job in the customer's own account, and calls pinned, unmodified [restic](https://restic.net) and [rclone](https://rclone.org) binaries plus the PostgreSQL and MariaDB client tools. A repository it writes is a standard restic repository (format 2). You can read it with plain `restic`, or with `brewless-backup recover`, which needs nothing from Brewless.

- Apache-2.0 ([LICENSE](LICENSE), [NOTICE](NOTICE)); restic (BSD-2) and rclone (MIT) ship unchanged, with their licences in [licenses/](licenses/).
- Image: `ghcr.io/brewless/brewless-backup:<semver>`, signed with cosign (keyless), with an SBOM and SLSA provenance. Binaries for Linux and macOS (amd64, arm64) are on the [releases](https://github.com/brewless/backup/releases) page.
- The interface between this runner and the Brewless control plane is the **contract** in [`contract/`](contract/). This repository holds a copy; the source of truth lives in `brewless/app` (see [contract/README.md](contract/README.md)).

## Status

Pre-1.0. The runner is the engine behind backups by Brewless, which are in their pilot on Brewless's own environments before general availability. Releases follow semantic versioning. Every runner release reads every older repository layout (`layout` in `recovery.json`, now 1), and CI keeps a fixture repository of each layout to prove it.

| Version | What changed |
| --- | --- |
| 0.2.0 | Separate delete rights: `forget`, pins and key removal moved to `maintain` as the prune identity; a takeover of a dead run removes every restic lock |
| 0.1.0 | First release: backups, restores, the Recovery Kit and `recover` |

The Brewless control plane pins the image by digest (`backup.image_digest` in `config/brewless.php` of `brewless/app`) and mirrors it into the customer's own registry, so a new release reaches a customer only when Brewless moves that pin.

## Verifying a release

Every release is built by [the release workflow](.github/workflows/release.yml) from its tag, signed keyless with [cosign](https://docs.sigstore.dev) through GitHub's OIDC, with an SBOM and SLSA provenance. Nothing is signed with a key we hold.

The binaries: download `SHA256SUMS` and `SHA256SUMS.sigstore.json` next to them, then

```sh
cosign verify-blob SHA256SUMS --bundle SHA256SUMS.sigstore.json \
  --certificate-identity-regexp '^https://github.com/brewless/backup/.github/workflows/release.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum --check --ignore-missing SHA256SUMS
```

The image:

```sh
cosign verify ghcr.io/brewless/brewless-backup:<version> \
  --certificate-identity-regexp '^https://github.com/brewless/backup/.github/workflows/release.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

The builds are reproducible: `scripts/build.sh dist <version> <commit>` on the tagged commit gives the same binaries.

## What it does

| Command | What happens |
| --- | --- |
| `backup` | Reads `plan.json` from the state bucket. Backs up every database, then every bucket, then the configuration, into the primary repository. Checks the new snapshots. Fills the secondaries with `restic copy`, writes the Recovery Kit to every destination, and reports. Never forgets or deletes anything. On the first run it makes the runner key and stores it in Secret Manager. A bucket with `source: mount` is left to the temporary Instance and reported as skipped, without an error. |
| `backup --source mount --run ID` | On the temporary Instance, after the job's run `ID`: only the buckets with `source: mount`, read through a read-only `rclone mount`, then check and the Recovery Kit, on the primary only. It holds no secondary's credentials and reports the secondaries skipped; the next job run's `restic copy` takes its snapshots there. Its snapshots carry `run:ID`, so the recovery point stays one; its own run id is `JOB_RUN_ID` (`ID-mount`). |
| `maintain` | Daily, as the prune identity. Per destination and per item: `forget`, but only where the item's newest backup run succeeded there and passed `check` (read from `runs/` in the state bucket). On its weekly day (Sunday in the plan's timezone) `prune`, then `check` of a subset; on the plan's monthly day `check` of all data. Never in the same run as a backup. |
| `maintain --request ID` | Pins or unpins a recovery point (`pin`, `unpin`: a tag change replaces snapshot files; reported as `point.tagged`) and removes keys (`remove-key`, reported as `key.removed`). These delete in a repository, so they run as the prune identity too. |
| `run restore\|dump\|restore-test\|test-destination\|recovery-key\|rotate-key\|rotate --request ID` | One-off work the control plane asks for through a request file in the state bucket. Restores, downloads and restore tests run in their own job, `…-restore`, as the restore identity; only an overwrite runs as the runner, because it first writes a snapshot of the target. A restore test loads every database of a recovery point into a temporary database the control plane made, checks tables, row counts and extensions, and reads a sample of every bucket back against its manifest; it removes nothing. `rotate-key` adds a new runner key to every repository and stores it in Secret Manager (`key.rotated`); the old key files go with a `remove-key` request afterwards. `rotate` copies every destination into a new repository with a new master key (full key rotation). |
| (plan.json `consistent`, `change_feed`) | Application-consistent mode asks the control plane for maintenance mode while the databases are taken; the change feed reads very large buckets only where the Object Storage log in Cockpit saw a change, and in full once a week. See `contract/contract.md`, "Application-consistent mode, change feed and key rotation". |
| `run selftest`, `selftest --offline` | Checks the tools, FUSE and the destinations. |
| `recover` | The offline recovery tool: `recover --kit recovery.json snapshots\|database\|bucket\|config\|check`. |

A PostgreSQL restore runs in one transaction (`psql --single-transaction`), with the dump's session `SET`s rewritten to `SET LOCAL`, so nothing leaks into Serverless SQL's pooled sessions. A restore into a new database signs in as the application's own user (`credentials: environment`: `DB_USERNAME` and `DB_PASSWORD` from the newest revision of the environment's secret), so the restored tables belong to it. A variables restore never reports values: it compares the snapshot's `config/env.dotenv` with the newest revision of the environment's secret and reports the key names that were added, removed or changed. With `apply`, the chosen names take the snapshot's values (or are removed when the snapshot lacks them) in a new revision of that secret, and every other name keeps today's value. If the secret has moved past the compared revision, the runner refuses with `stale` and writes nothing.

Exit codes: 0 success, 2 partial, 3 failed, 4 refused (overlap guard, wrong environment, a version too new, an expired request), 5 configuration error.

Runs of one environment never overlap: `status.json` names the running run, with a heartbeat every minute, and another run refuses to start (exit 4) until that heartbeat is 10 minutes old. A run that finds an older heartbeat takes over: it records the dead run as `abandoned` and removes every restic lock from the environment's repositories (`restic unlock --remove-all`). A plain `unlock` would not do: restic counts a lock of another host stale only after 30 minutes, and the dead run's job ran on another host.

### Databases

- **Native export** (Serverless SQL, Managed Database). The provider's newest backup is downloaded as a stream and converted with `pg_restore -f -` to plain SQL, which goes straight into `restic backup --stdin-from-command`. Nothing is written to disk and the database is not woken. If the newest native backup is older than 26 hours, the runner falls back to a direct dump and says so in the report. A backup whose download link is already prepared (Brewless prepares one before each run of a Managed Database, because Scaleway refuses the export itself to a read-only role) is downloaded from that link without asking for a new one.
- **Direct dump**: `pg_dump -Fp` (PostgreSQL 15–18, client 18) or `mariadb-dump --single-transaction --routines --triggers --events`. Serverless SQL signs in through IAM. A Managed Database uses a read-only `brewless_backup` user whose `{"user","password"}` is mounted at `/secrets/db/<item ULID>`.
- Every dump gets `db/<name>.meta.json` beside it, in a second snapshot: version, extensions, encoding, schemas, roles and grants (never passwords), and row estimates.
- Plain SQL deduplicates: restic compresses (zstd) and stores only the chunks that changed.

### Buckets

Each bucket is read in one of two ways, as the plan item's `source` says:

- `copy` (the default): `rclone copy --use-server-modtime` copies the bucket to the job's disk, every object a file with its LastModified time, and the copy is removed after the run. A Scaleway Serverless Job cannot mount (it has no `CAP_SYS_ADMIN`), so this is how a job backs up a bucket. Before copying, the runner compares the bucket's listed size with the free disk space and `limits.copy_bytes` (8 GB by default); a bucket that does not fit fails with `source_too_large` and nothing is copied.
- `mount`: a read-only `rclone mount` with `--use-server-modtime` (and a one-minute directory cache, which keeps the mount under 1 GB at a million objects), only on the temporary Instance, for buckets larger than a job's disk. It needs `/dev/fuse` and `CAP_SYS_ADMIN`, also as root.

Both give restic the same tree, and `restic backup --ignore-inode --ignore-ctime` reads only new and changed objects into the repository. S3 metadata (content type, cache control, disposition, encoding, checksums, `x-amz-meta-*`) goes into `manifest/<bucket>.jsonl` in the same snapshot. The manifest is incremental: only objects whose size, last-modified time or ETag changed get a HEAD request. Exclusions per prefix (`cache/`), name pattern (`*.tmp`) or path pattern (`logs/**/*.gz`). Big buckets can be split into one snapshot per top-level prefix (`shard: prefix`).

`brewless-backup selftest --offline` mounts a local directory through FUSE and reads a file back, and logs the effective uid, whether `CAP_SYS_ADMIN` is effective and whether `/dev/fuse` is writable.

### Configuration

`env-snapshot.json` (brewless.yml, release, DNS and CDN records, as written by the control plane) and, unless the plan says `"secrets": false`, the environment's dotenv, read from Secret Manager in the customer's account. Both go into the `config/` snapshot.

### Safety rules

1. `forget` runs only in `maintain`, and per item only on a destination whose newest `backup` run for that item succeeded and passed `check`. A backup never forgets.
2. `--keep-last` is never below 3, and pinned snapshots (`pinned` tag) are always kept. `forget` runs per item and part with `--group-by ''`.
3. `prune` runs only in `maintain`, on its weekly day, and not on a destination where `forget` failed in that run.
4. On buckets with Object Lock, deletions become delete markers. The runner never asks for a governance bypass.
5. A secondary is only filled from a primary that passed `check`.

### Who may delete

Three identities touch a repository (contract "Identities"). The **runner** (`backup`, `run`) may write, but may delete only under the repository's `locks/`, where restic keeps its lock files, and `.brewless-test/`, where the capability test puts its probe object; the repository bucket's policy says so. The **prune** identity (`maintain`, its own job) holds the only other delete right: `forget`, `prune`, pin and unpin, `remove-key`. The **restore** identity only reads the repository. A stolen runner key can therefore add data, but not remove snapshots or packs, even on a bucket without Object Lock.

The runner keeps to that: `backup`, `run` and the copy to a secondary delete nothing else. A recovery key that was made but not handed over, and a rotated runner key's old key files, stay until a `remove-key` request removes them; the first's password was never shown and opens nothing. In the state bucket the runner writes only `status.json`, `runs/`, `kit/` and `handover/`, and cannot rewrite `plan.json`, whose retention steers what `maintain` forgets. `TestRunnerDeletesOnlyLocks` runs all of this against MinIO with a runner key that has exactly those rights.

The exception is a **Bunny Storage** secondary. A storage zone has a single password, so the runner and `maintain` use the same one, and the runner can delete there. That is why a Bunny secondary is never called immutable.

### Secrets

Nothing secret goes into an argument, a file on disk or a report. restic, rclone and the database tools get their credentials through environment variables set per call. Every log line, tool output and error message passes a scrubber that removes known secret values and anything shaped like a key, a password, a DSN with a password, a signed URL or a dotenv value. The integration and unit tests feed known secrets through every path and check that none comes out.

## Recovering without Brewless

Every destination holds `RECOVERY.md` and `recovery.json` at its root; the Brewless console and `brewless backup:kit <environment>` download the same two files as the Recovery Kit. Neither holds a key. With them, an access key that can read the bucket and your **recovery key**:

```sh
export AWS_ACCESS_KEY_ID=… AWS_SECRET_ACCESS_KEY=…     # asked when unset
export RESTIC_PASSWORD_FILE=./recovery-key.txt          # or RESTIC_PASSWORD; asked when unset

# the recovery points
brewless-backup recover --kit recovery.json snapshots

# a database into a new PostgreSQL database (extensions from meta.json first), or to a file
brewless-backup recover --kit recovery.json database app-db --psql "postgresql://app@host:5432/app"
brewless-backup recover --kit recovery.json database app-db --point run:<id> --output app-db.sql

# a bucket into a new bucket, with its metadata from the manifest (TO_AWS_* for another key), or as files
brewless-backup recover --kit recovery.json bucket app-files --to s3://new-bucket/ --to-endpoint https://s3.nl-ams.scw.cloud --to-region nl-ams
brewless-backup recover --kit recovery.json bucket app-files --target-dir ./files

# brewless.yml, the release, DNS and CDN records (and the dotenv when the backup included it)
brewless-backup recover --kit recovery.json config --target-dir ./config

# read 5% of the repository to see it is whole
brewless-backup recover --kit recovery.json check
```

`--destination <ULID>` picks another repository of the kit than the primary, for example a copy at another provider. `RECOVERY.md` gives the same steps with plain `restic` and `rclone`, filled in for that environment. Repository layout and versions are in [docs/layout.md](docs/layout.md). Duration and memory for large buckets are in [docs/measurements.md](docs/measurements.md).

The full walkthrough, with what the kit holds and how to read a locked bucket as of a moment, is in the Brewless documentation: [Recovering without Brewless](https://docs.brewless.eu/backups/recovery-kit). How backups by Brewless work around this runner: [docs.brewless.eu/backups](https://docs.brewless.eu/backups/how-it-works).

## Development

```sh
go test ./...                       # unit tests, including the contract schemas
scripts/it.sh                       # integration: MinIO (Object Lock), PostgreSQL 15–18 + pgvector, MariaDB 11
CONTAINER=podman scripts/it.sh -run TestEndToEnd
BB_IT_MEASURE=1 scripts/it.sh -run TestMeasure   # dump format and object-count measurements
scripts/build.sh dist 0.0.0-dev $(git rev-parse HEAD)   # reproducible binaries
docker build -t brewless-backup:dev . && scripts/image-check.sh brewless-backup:dev
```

See [CONTRIBUTING.md](CONTRIBUTING.md) and [SECURITY.md](SECURITY.md).
