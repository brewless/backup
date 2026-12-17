# Backups (BL-388): the contract between the control plane and the runner

This document is the agreement between the parts of Backup & Disaster Recovery. Each part is built against it, and a change here is a change in every part. The decisions behind it are in ADR 0020; the threat model is in `threat-model.md` next to this file. The machine-readable half of the contract is in `schemas/` (JSON Schema, draft-07), with valid examples in `examples/` and documents each schema must refuse in `examples/invalid/`. Both parts test against these files: the runner in Go, the control plane in Pest. Where this text and a schema disagree, the schema wins and this text is fixed. The snippets below are shortened; the files in `examples/` are complete.

- **The runner** (`brewless/backup`, public, Apache-2.0): a Go binary, `brewless-backup`, in the image `ghcr.io/brewless/brewless-backup:<semver>`. It runs as Scaleway Serverless Jobs in the customer's own account and calls pinned `restic`, `rclone`, `pg_dump`/`pg_restore` and `mariadb-dump` binaries. The same binary is the offline recovery tool (`brewless-backup recover`).
- **The control plane** (`brewless/app`): decides the policy, provisions and deprovisions everything in the customer's account, writes the plan, receives the reports, watches for missed runs, mails, starts restores and shows the console pages.
- **The customer**, without Brewless: the Recovery Kit (`RECOVERY.md` and `recovery.json` at the root of every destination) and the recovery key are enough to restore with the runner binary or with plain restic and rclone.

Nothing here passes backup data through Brewless. The control plane sees names, sizes, times, counts and snapshot ids, never object contents, database rows, variable values or keys.

## Versions

Every JSON document in this contract carries `"version": 1`. A reader refuses a document with a higher major version than it knows and names the version in its error. Fields may be added within a version; a reader ignores fields it does not know. Removing or changing the meaning of a field is a new version, and the control plane keeps writing the old version for as long as runners that read it are deployed.

The layout of the data inside a repository has its own number, `layout` (now 1), recorded in `recovery.json`. Every runner release can read every older layout; `brewless/backup` keeps fixture repositories of each release in CI to prove it.

## What Scaleway can and cannot do

From the research in BL-388 §4.2 and §10. Phase 0 did not measure these (ADR 0020, "Open points"); the runner's integration tests and the pilot do.

- **Serverless Jobs**: at most 24 h, 6 vCPU, 16 GB RAM, 10 GB of local disk (`/tmp` is RAM, so the runner writes to the disk path or streams). No Private Network. Several cron triggers per job, each with a timezone. Retries up to 5. Up to 20 Secret Manager references per definition. Runs are kept 60 days (`ListJobRuns`). fr-par, nl-ams and pl-waw, not it-mil.
- **Serverless SQL**: one logical backup a day, kept 7 days. `POST /serverless-sqldb/v1alpha1/regions/{region}/backups/{id}/export` gives a `download_url` to a `.pg_dump` file. No manual backup, no PITR. fr-par only. A `pg_dump` wakes the database.
- **Managed PostgreSQL/MySQL**: autobackups, manual backups and "prepare export" with a download URL. One Private Network per instance.
- **Object Storage**: versioning and Object Lock (Governance or Compliance, default retention), cannot be switched off once on. No replication, inventory or event notifications. Bucket policies are allow-only and replace the existing policy. Bucket names are global per region.
- **One key works in one project at a time**; `ACCESSKEY@<project_id>` reaches another project when the key's IAM application has a policy for it.

## Names

`<project12>` is the first 12 characters of the Scaleway project id without dashes. `<env10>` is the last 10 characters of the environment's ULID, lower case. Bucket names stay under 63 characters whatever the application is called.

| What | Name | Where |
| --- | --- | --- |
| Repository bucket (primary destination) | `brewless-backups-<project12>-<env10>` | The environment's project, in the destination region (fr-par → nl-ams; nl-ams, pl-waw, it-mil → fr-par) |
| State bucket | `brewless-backup-<project12>-<region>` | The environment's project and region. One per project and region, a prefix per environment |
| Job definitions | `brewless-backup-<app>-<env>-<command>` (`backup`, `maintain`, `run`, `restore`) | The environment's project and region (fr-par when the region is it-mil) |
| IAM application, runner | `brewless-backup-runner-<project12>-<env10>` | The customer's organisation. One per environment (BL-398); IAM application names are unique per organisation, so the project stays in the name. At most 47 characters |
| IAM application, restore | `brewless-backup-restore-<project12>-<env10>` | Same |
| IAM application, prune | `brewless-backup-prune-<project12>-<env10>` | Same |
| Runner key (restic password) | Secret `brewless-backup-<app>-<env>` under the path `/brewless-backup-key/<app>-<env>/`, made by the control plane with one blank version (Scaleway cannot mount a secret without a version); the runner's first `backup` run stores the key | The environment's project, Secret Manager |
| Runner key, second copy (v2, BL-401) | Secret `brewless-backup-<app>-<env>` under the same path `/brewless-backup-key/<app>-<env>/`, made by the control plane with one blank version; every `backup` run writes the key there when the copy is blank or another key | The environment's project, Secret Manager of the primary repository's region (fr-par → nl-ams; nl-ams, pl-waw, it-mil → fr-par), only with `runner_key_mirror` in the plan |
| Prune application key | Secrets `brewless-backup-<app>-<env>-prune-access-key` and `-prune-secret-key`, under the path `/brewless-backup-prune/<app>-<env>/` | Same. A path outside `/brewless-backup/`, so neither the runner's nor the restore's Secret Manager condition reaches it; mounted only in the `…-maintain` job |
| Webhook secret | Secret `brewless-backup-<app>-<env>-webhook` | Same |
| Credentials of a secondary destination | Secrets `brewless-backup-dest-<destination ULID>-access-key` and `-secret-key` | Same; the control plane only holds the reference. An environment set up after the destination was added gets them during provisioning (step `destinations`): when its project holds the secrets by name already (environments in one project share them), the control plane uses their ids and reads nothing; otherwise it copies them from the Secret Manager of another set-up environment, trying each in turn, reading the values back for that moment only, in memory, and never storing or logging them. A key that stays missing is recorded once (`backup.destination_key_missing`). When no environment has them, the console asks for the key again. Removing the destination deletes them from every environment; the data in the destination's bucket stays |
| Database user for backups (Managed PostgreSQL/MySQL) | Secret `brewless-backup-<app>-<env>-db-<item10>`, user `brewless_backup` with read-only rights, made by the control plane. For an item with `databases: "all"` the control plane gives it `readonly` on every database of the instance when it provisions, and again in the hourly check for a database added since (`PUT /privileges`), so a new organisation's database is read at the latest one check later; before that the runner reports it as `source_denied` | Same. `<item10>` is the last 10 characters of the item's ULID. Serverless SQL needs none: the runner signs in through IAM |
| Image | `rg.<region>.scw.cloud/<namespace>/brewless-backup@sha256:...` | Mirrored into the customer's registry namespace; the source is `ghcr.io/brewless/brewless-backup` pinned by digest in `config/brewless.php` (`backup.image`, `backup.image_digest`) |

Every secret above sits under the Secret Manager path `/brewless-backup/<app>-<env>/` and is mounted into the jobs by Scaleway; no backup identity reads that folder through the API. The runner key alone sits under `/brewless-backup-key/<app>-<env>/`, the only folder the runner's IAM policy reaches (see "Identities"), and the prune key under `/brewless-backup-prune/<app>-<env>/`. A runner key made before BL-398 under `/brewless-backup/` is moved by the control plane on the next provisioning; its id stays.

**Before the applications per environment.** Until BL-398 every environment of a project shared `brewless-backup-runner-<project12>`, `brewless-backup-restore-<project12>` and `brewless-backup-prune-<project12>`. The next provisioning of such an environment makes its own three applications, puts a key of each into the same secrets as a new version (the secret half first, the access key last, so a run that breaks off is finished by the next one; the jobs bind `latest` and keep their references), and points the repository and state bucket policies at them. Its last step, `retire`, deletes the keys of the shared applications it replaced, and deletes a shared application (its policy first) only when no backup setup of the organisation names it and it has no key left at Scaleway (an environment that has not moved yet, or another organisation's in the same project). Every key and application it removes is in the step's output and the audit trail (`backup.identities_retired`). A key in the secrets that belongs to any other application is replaced but never deleted. `php artisan brewless:backups:provision <reason>` runs that provisioning for every environment with backups on. Without a reason it uses the runner release config pins (`runner-<version>-<digest12>`), and Brewless's own `brewless.yml` runs it so as a release command: a newly pinned runner reaches every environment set up before it once, since the jobs keep the image of their first provisioning otherwise. Until then the console refuses to rotate the runner key of such an environment (`runner_outdated`).

Every one of these resources is described as `Brewless backups for <app>/<env>`, so the customer recognises it in the Scaleway console. Brewless removes none of them by itself (see "Leaving").

## The image and its commands

The runner is `/usr/local/bin/brewless-backup`. It writes logs to stdout as JSON lines, through a scrubber that removes anything that looks like a key, a password, a DSN with a password, a presigned query string or a dotenv value (see `threat-model.md`, T-L1).

| Command | Runs as | What it does |
| --- | --- | --- |
| `backup` | Job `…-backup`, on its cron triggers (the plan's schedule), and started by the control plane for "Back up now" | Reads `plan.json`, takes every item in order (databases first, then buckets, then the configuration snapshot) into the primary repository, checks the new snapshots, fills the secondaries with `restic copy`, rewrites the Recovery Kit on every destination, and reports. Initialises a repository and its runner key the first time. |
| `backup --source mount --run <run_id>` | The temporary backup Instance `brewless-backup-<app>-<env>-instance-<run10>`, started by the control plane after the job's `run.finished` for that run | Takes only the plan's bucket items with `source: mount` (read-only `rclone mount`, which the Instance allows), then `check` and the Recovery Kit on the primary only: it holds no secondary's credentials (T-K6), reports the secondaries `skipped`, and the next job run's `restic copy` takes its snapshots there. No databases, configuration snapshot or build context. It tags its snapshots `run:<run_id>` of the job's run, so the recovery point stays one; its own run id (for reports and `status.json`) is `JOB_RUN_ID`, which the control plane sets to `<run_id>-mount`. Same overlap guard. A plain `backup` (the job, `--source copy` by default) never mounts: it reports each `mount` item as `skipped` with the message "on the Instance"; the recovery point counts as complete only when the Instance's `run.finished` for those items arrives. |
| `maintain` | Job `…-maintain`, daily cron after the backup window, as the prune IAM application | Per destination: `forget` per item with that destination's policy, then on its weekly day (Sunday in the plan's timezone) `prune` and `check --read-data-subset` (on the monthly full-check day `check` reads everything). Started through the API with `args` (`maintain --request <id>`) it also handles the requests that delete repository files: `pin` and `unpin` (a tag change replaces snapshot files) and `remove-key` (`restic key remove` deletes `keys/<id>`). The daily cron runs at the backup's `at` plus 3 hours; for an hourly or cron schedule at 05:15 in the environment's timezone. Never in the same run as a backup. |
| `run` | Job `…-run`, started only through the API with `args` | One-off work the control plane asks for: `test-destination`, `recovery-key`, `rotate-key`, `selftest`, and a restore with `overwrite: true` (it writes a pre-restore snapshot into the repository, which only the runner may do). |
| `run restore`, `run dump` | Job `…-restore`, started only through the API with `args`, as the restore IAM application | Every restore and download except an overwrite. A separate definition because a job's secrets (and so its identity) belong to the definition. |
| `recover` | On a laptop, from the GitHub release or the image | The offline tool. Reads `recovery.json` and asks for the recovery key; needs nothing from Brewless. |

Exit codes: 0 success, 2 partial (at least one item failed), 3 failed, 4 refused (overlap guard, bad plan, version too new), 5 configuration error (missing variable or secret). A run that exits non-zero has already written `status.json` and sent its report when it could.

### Environment

| Variable | Source | Meaning |
| --- | --- | --- |
| `BB_ORGANISATION` | plain | The organisation's slug at Brewless |
| `BB_ENVIRONMENT` | plain | The environment's ULID |
| `BB_REGION` | plain | The environment's region (where the sources are) |
| `BB_PROJECT_ID` | plain | The environment's Scaleway project |
| `BB_STATE_BUCKET` | plain | The state bucket |
| `BB_STATE_REGION` | plain | The state bucket's region |
| `BB_STATE_PREFIX` | plain | `<environment ULID>/` |
| `BB_ACCESS_KEY`, `BB_SECRET_KEY` | Secret Manager | The key of the runner (or, for `run restore`, the restore) IAM application |
| `BB_REPOSITORY_PASSWORD` | Secret Manager (`brewless-backup-<app>-<env>`), mounted as a file at `/secrets/repository` | The runner key. Blank on the very first run; `backup` then makes it (see "Keys") |
| `BB_RUNNER_KEY_SECRET_ID` | Variable of the job definition | The id of the runner key secret (`brewless-backup-<app>-<env>`), which the control plane made and records in the setup. The runner reads (`AccessSecretVersion`) and adds versions (`CreateSecretVersion`) only by this id and never lists or searches secrets: a list names no secret, so the runner's Secret Manager condition refuses it (measured on the pilot, 2 December 2026: `GET /secrets?name=` gave 403). Whether an access by id passes the condition is checked on the pilot |
| `BB_PRINCIPAL` | plain, optional | The id of the IAM application whose key the job runs with (the runner's, or for `run restore` the restore's): the user name for Serverless SQL. The control plane knows it from making the identity. Without it the runner asks IAM (`GET /iam/v1alpha1/api-keys/<key>`), which the runner's policy refuses (403 on the dr-drill on test, 17 December 2026) |
| `BB_WEBHOOK_URL` | plain | `https://<central>/webhooks/backup/<organisation>/<environment>` |
| `BB_WEBHOOK_SECRET` | Secret Manager | HMAC secret for the reports |
| `BB_DEST_<ULID>_ACCESS_KEY`, `BB_DEST_<ULID>_SECRET_KEY` | Secret Manager | Credentials of each secondary destination, by the destination's ULID |
| (file) `/secrets/db/<item ULID>` | Secret Manager, `brewless-backup-<app>-<env>-db-<item10>`, mounted as a file | JSON `{"user","password"}` of the database user for a database item whose plan says `"credentials": "secret"`, and of a restore target that says the same (by the target's id). One secret per database, so a job stays under Scaleway's 20 references |
| `BB_DEADLINE` | plain, set per run by the control plane when it starts a run | RFC 3339; the runner stops new work after it |

Arguments go in `args` (`run restore --request <id>`), never in variables, because a job definition's variables are shared by every run.

The runner signs S3 requests itself (SigV4, `s3.<region>.scw.cloud`) and calls Scaleway's APIs with `X-Auth-Token: BB_SECRET_KEY`. restic and rclone get their credentials through their own environment variables, set by the runner for each call and never written to disk.

## Identities

| IAM application | Permissions (scoped to the environment's project) | Used by |
| --- | --- | --- |
| `brewless-backup-runner-<project12>-<env10>` | `ObjectStorageObjectsRead` on the source buckets and the state bucket; `ObjectStorageObjectsWrite` on the state bucket and the repository bucket; `ObjectStorageObjectsDelete` on the repository bucket (under Object Lock that only makes delete markers) and on `<prefix>runs/` and `<prefix>handover/` in the state bucket; `ServerlessSQLDatabaseReadOnly`; `RelationalDatabasesReadOnly` plus backup export; `SecretManagerSecretAccess` (read versions) and `SecretManagerSecretCreate` (add the first run's runner key with `CreateSecretVersion`; it also allows making new secrets), both with the resource-level condition `resource.name == "/brewless-backup-key/<app>-<env>/brewless-backup-<app>-<env>"`: its own environment's runner key and nothing else. With `backup.secrets: true` (off by default since 2 December 2026) one rule more, `SecretManagerSecretAccess` with `resource.name == "/brewless/<app>-<env>-env"`, so it reads its own environment's secret for the configuration snapshot (by id and revision, from `env-snapshot.json`); switching `backup.secrets` provisions again, which adds or takes away that rule. No runner reaches another environment's runner key or variables (BL-398). An application shared by a project before BL-398 keeps `resource.name.startsWith("/brewless-backup-key/")` and no variables rule until its last environment has moved. **Unverified:** Scaleway documents `startsWith` on `resource.name`; the exact match is checked on the pilot against Brewless's test account. If it does not hold, the runner cannot read or store its key and the backup fails with `secret_missing`; it never reads more | `backup`, `maintain`, `run` except restores |
| `brewless-backup-restore-<project12>-<env10>` | Read on the repository bucket; read and write on the state bucket (`status.json`, `runs/`, `kit/`, and delete on `requests/`), granted when a restore starts and taken away when it ends; write only on the restore target Brewless names in the request (a new bucket or database it made for the restore, or the restore bucket for a download); for a variables restore or a restore with `credentials: "environment"`, `SecretManagerSecretAccess` (and for variables `SecretManagerSecretCreate`) with the condition `resource.name == "/brewless/<app>-<env>-env"`, granted for the restore only. Unverified: Scaleway documents `startsWith` on `resource.name`; an exact match is checked on the first provisioning, and the grant stays off until it holds | `run restore`, `run dump` |

Bucket policies on the repository bucket allow only the environment's own applications (runner, restore and prune) to read and write objects, so no other environment's backup identity reaches it (allow-only, like `ScalewayRuntime::isolateBackups`). Brewless's connection key may change the bucket's settings and policy but never read or write its objects; a bucket policy cannot name the account owner, who keeps access through the console's own rights. While an overwrite with `credentials: "environment"` runs (it runs as the runner, see `run`), the runner's policy gets one more rule: `SecretManagerSecretAccess` and `SecretManagerSecretCreate` with the condition `resource.name == "/brewless/<app>-<env>-env"`, the environment's own secret only, on the environment's own runner application: every secret Brewless keeps in the project sits in the one `/brewless` folder, including the build registry key with Brewless's connection secret, so a prefix match would reach them all. The control plane adds it when it starts the run and removes it when the run reports or the request expires.

The **prune** application `brewless-backup-prune-<project12>-<env10>` holds the only delete permission on the repository bucket outside `locks/`:

| IAM application | Permissions (scoped to the environment's project) | Used by |
| --- | --- | --- |
| `brewless-backup-prune-<project12>-<env10>` | Read on the repository and state buckets; write and delete on the repository bucket; write on the state bucket (`status.json`, `runs/`, delete on `requests/`); no Secret Manager rights beyond its own job's mounted secrets | `maintain` |

The runner application keeps write on the repository bucket but may delete only under `<prefix>locks/` (restic removes its own lock files) and `<prefix>.brewless-test/` (the destination test removes its own probe object), set in the repository bucket's policy by object prefix. A compromised runner key can therefore add data but not remove snapshots or packs, also on a bucket without Object Lock. The prune key is mounted only in the `…-maintain` job.

Secondaries at another provider have one credential per destination; Bunny Storage has a single password per storage zone, so the runner and `maintain` share it there. That secondary is the one place where the runner can delete, which is why it is never called immutable.

The application's own storage key and Brewless's connection key get no access to the repository bucket through the bucket policy.

## The state bucket

Private, versioned, with a lifecycle rule that expires `runs/` objects after 400 days and noncurrent versions after 30 days. Excluded from every backup. One prefix per environment, `<environment ULID>/`. The control plane writes the plan and the configuration snapshot; the runner writes everything else.

| Key (under the prefix) | Written by | Contents |
| --- | --- | --- |
| `plan.json` | control plane | What to back up, where and how. Schema `plan.schema.json` |
| `env-snapshot.json` | control plane | The configuration snapshot. Schema `env-snapshot.schema.json` |
| `status.json` | runner | The current state, with a heartbeat. Schema `status.schema.json` |
| `runs/<run_id>.json` | runner | The full report of one run, the same `data` as the webhook's `run.finished`. Kept 400 days |
| `requests/<request ULID>.json` | control plane | A restore, dump, destination test, recovery-key, rotate-key, remove-key, pin or unpin request (see below). Deleted by the job that handled it |
| `handover/<request ULID>.json` | runner | The encrypted recovery key, until the control plane has it (see "Keys"). Deleted by the control plane after reading |
| `kit/recovery.json`, `kit/RECOVERY.md` | runner | The latest Recovery Kit, the same files as at every destination; the console's kit download reads these |

**Bucket policy.** The state bucket has an allow-only policy, because whoever can rewrite `plan.json` (its retention) steers what `maintain` forgets and prunes as the prune application:
- Brewless's connection key: everything.
- each environment's runner, restore and prune applications: read on that environment's prefix only, in statements of its own per environment (their `Sid` ends in `<env10>`), rebuilt from every setup on each provisioning, so no mid-path wildcards are needed;
  - write only on `status.json`, `runs/*`, `kit/*`, and for the runner also `handover/*`;
  - delete on `requests/*` (restore and prune), and for the runner also `runs/*`, `handover/*` and `requests/*`.
- list on the bucket for every environment's applications: one statement; a listing shows names, never contents.
- An environment that has not moved off the applications its project shared (see "Names") gets its statements with those, on its own prefix only. That is six statements per environment, so the size limit of a Scaleway bucket policy (not measured) caps the environments per project and region.
- Nobody but the connection key writes `plan.json`, `env-snapshot.json` or `requests/`. The application's own storage key is not in the policy.

The control plane writes `plan.json` and `env-snapshot.json` on every manifest apply, release, DNS change, edge change, policy or destination change, and when backups are switched on. The runner reads them at the start of every run and refuses (exit 4) a plan whose `environment` is not `BB_ENVIRONMENT`.

### `plan.json`

```json
{
  "version": 1,
  "organisation": "coding-agency",
  "environment": "01m4zwek75be66z5a1xnm9v2e1",
  "application": "privasearch",
  "environment_slug": "production",
  "region": "fr-par",
  "written_at": "2026-12-01T16:40:00Z",
  "enabled": true,
  "timezone": "Europe/Amsterdam",
  "schedule": {"kind": "daily", "at": "03:30"},
  "retention": {"last": 3, "hourly": 0, "daily": 30, "weekly": 0, "monthly": 0, "yearly": 0},
  "secrets": true,
  "items": [
    {"id": "01m50050fz9g3ap6az4zajqk2m", "kind": "serverless_database", "name": "privasearch-production",
     "region": "fr-par", "external_id": "cdfa5f33-a29f-457f-bf7b-5472ccc8b715", "engine": "postgresql",
     "method": "native_export", "database": "privasearch", "credentials": "iam"},
    {"id": "01m5abc...", "kind": "bucket", "name": "privasearch-production-originals", "region": "fr-par",
     "exclude": ["cache/", "*.tmp"], "shard": "none"}
  ],
  "excluded": [
    {"id": "01m5def...", "kind": "bucket", "name": "privasearch-production-backups", "reason": "app_backup_bucket"}
  ],
  "unsupported": [],
  "destinations": [
    {"id": "01m9aaa...", "role": "primary", "kind": "scaleway", "region": "nl-ams",
     "endpoint": "https://s3.nl-ams.scw.cloud", "bucket": "brewless-backups-1f116b86341d-a1xnm9v2e1",
     "prefix": "repo", "path_style": false, "lock": {"mode": "governance", "days": 37}, "retention": null},
    {"id": "01m9bbb...", "role": "secondary", "kind": "bunny", "region": "de",
     "endpoint": "https://storage.bunnycdn.com", "bucket": "acme-backups", "prefix": "privasearch-production",
     "path_style": true, "lock": null, "retention": {"last": 3, "monthly": 12}}
  ],
  "limits": {"run_seconds": 79200, "check_subset_percent": 1, "full_check_day": 1, "copy_bytes": 8000000000}
}
```

- `schedule.kind` is `daily` (with `at`), `hourly` (with `minute`) or `cron` (with `expression`). The cron triggers at Scaleway are made from it by the control plane; the runner only reads it to compute `next_run_at` and the grace period.
- `method` for a database: `native_export` (the provider's newest backup, exported) or `dump` (a direct dump). With `native_export`, the runner falls back to `dump` when the newest native backup is older than 26 hours, and says so in the item's result (`fallback: "dump"`). `dump` against a Managed Database without a public endpoint is refused by the control plane before it reaches the plan (it becomes `unsupported` until the Instance fallback exists).
- `credentials` for a database: `iam` (Serverless SQL, the runner's own IAM application) or `secret` (the file `/secrets/db/<item ULID>`). A run that needs a secret it does not find fails that item with `secret_missing`; with `native_export` the secret is only needed for the fallback to `dump`.
- `databases: "all"` (only for kind `database`, a Managed Database instance; BL-398): every logical database on the instance is backed up, each as an export of its own, so an application with one database per organisation (stancl/tenancy) is covered, including databases made after the plan was written. The runner lists the instance's databases through the API (`ListDatabases`) at the start of the item and leaves out `rdb`, `_rdb`, `postgres`, `template0`, `template1` and every name in `exclude_databases`. `database` still names the item's main database. `method` and `credentials` hold for each database: with `native_export` the runner takes that database's newest native backup, and falls back to a dump of that database alone. A database the runner cannot read fails on its own (`source_denied`); the others go on.
- `excluded` and `unsupported` are listed so the runner can tell the difference between "not asked" and "forgotten" when it checks a snapshot against the plan, and so `recovery.json` can say what is not in the backup. `reason` is one of `app_backup_bucket`, `repository`, `state`, `malware`, `edge_storage`, `customer_excluded`, `shared_elsewhere`, `cache`, `no_export_api`.
- `retention` at the top is the primary's policy. A destination's own `retention` overrides it for that destination. `last` is never below 3: the control plane writes at least 3 whatever the customer asked.
- `lock.days` is the default retention on the bucket, which the control plane set when it made it; the runner only reads it to report.
- `source` for a bucket: `copy` (the runner copies the bucket to the job's disk with `rclone copy`, keeping object times, then runs restic on that folder; the default in a Serverless Job, which cannot mount because it has no `CAP_SYS_ADMIN`) or `mount` (a read-only `rclone mount`, only on the temporary Instance). The control plane chooses `mount` and the Instance for a bucket whose size is above `limits.copy_bytes` (8 GB by default, below the job's 10 GB disk), and `copy` otherwise. A `copy` item whose bucket outgrew the disk fails with `source_too_large` and is moved to the Instance on the next plan.
- The credentials of a destination are never in the plan. The runner finds them as `BB_DEST_<ULID>_*`.

### `env-snapshot.json`

The configuration of the environment as Brewless knows it, without a single secret value. Schema `env-snapshot.schema.json`.

```json
{
  "version": 1,
  "environment": "01m4zwek75be66z5a1xnm9v2e1",
  "written_at": "2026-12-01T16:40:00Z",
  "trigger": "release",
  "manifest": "organisation: coding-agency\napplication: privasearch\n...",
  "manifest_hash": "sha256:9f2c...",
  "settings": {"region": "fr-par", "framework": "laravel", "php": "8.4", "sizing": {"web": {"min": 0, "max": 5, "memory": 512, "cpu": 500}}, "crons": [], "workers": [], "realtime": null},
  "resources": [{"kind": "serverless_database", "name": "privasearch-production", "region": "fr-par", "desired": {"engine_version": "16", "cpu_min": 0, "cpu_max": 4}}],
  "release": {"id": "01m...", "git_sha": "40f13e10683f...", "image": "rg.fr-par.scw.cloud/brewless-1f116b86/privasearch@sha256:..."},
  "dns": [{"zone": "privasearch.eu", "name": "@", "type": "CNAME", "value": "privasearch.b-cdn.net", "ttl": 300}],
  "edge": {"pull_zone": "privasearch-production", "hostnames": ["privasearch.eu"], "settings": {"cache": "365d"}},
  "secret": {"id": "c5a0...", "name": "privasearch-production-env", "revision": 14, "keys": ["APP_KEY", "DB_PASSWORD", "MAIL_PASSWORD"]}
}
```

`secret.keys` are names only. The values reach the backup only when `plan.json` has `"secrets": true`, which the customer turns on (`backup.secrets: true`; the default is off): the runner then reads that revision of the secret in the customer's account and stores it in the snapshot as `config/env.dotenv`, encrypted by restic like everything else. Brewless never sees it.

### `status.json`

Written by the runner at the start of a run, every 60 seconds while it runs (the heartbeat), and at the end. Schema `status.schema.json`.

```json
{
  "version": 1,
  "environment": "01m4zwek75be66z5a1xnm9v2e1",
  "runner": "1.0.0",
  "updated_at": "2026-12-02T02:31:00Z",
  "running": {"run_id": "6a0f...", "command": "backup", "started_at": "2026-12-02T02:30:01Z", "heartbeat_at": "2026-12-02T02:31:00Z", "item": "privasearch-production"},
  "last": {"run_id": "59ee...", "command": "backup", "status": "successful", "started_at": "...", "finished_at": "...", "reported": true},
  "last_success_at": "2026-12-01T02:41:12Z",
  "next_run_at": "2026-12-03T02:30:00Z",
  "unreported": ["58aa..."],
  "destinations": {"01m9aaa...": {"repository_id": "c1d2...", "repository_bytes": 1830291002, "snapshot_count": 94, "last_success_at": "..."}}
}
```

- **The overlap guard.** A run refuses to start (exit 4, report `run.refused`) while `running` names another run whose `heartbeat_at` is less than 10 minutes old. A heartbeat older than that is a dead run: the new run takes over, records it as `failed` with `error: "abandoned"`, and removes every restic lock of the environment's repositories (`restic unlock --remove-all`). restic itself counts a lock from another host as stale only after 30 minutes, so a plain `unlock` would leave the dead run's lock and make the exclusive `check` fail; the guard has already proved that no run of this environment is alive. Restores with `--no-lock` are not affected.
- `unreported` lists runs whose report did not reach Brewless. Every run first resends those from `runs/` (oldest first, at most 20), then its own.

## Inside a repository

Every destination is a restic repository (format version 2, zstd). `restic backup --stdin-from-command` stores exactly one file per snapshot, and spooling a dump to disk would break the job's 10 GB, so a database is two snapshots (data and meta). A run makes one or two restic snapshots per item (more for a sharded bucket) and one for the configuration, all with `--host brewless-backup` and tagged with the run, so a **recovery point** is the set of snapshots that share a `run:` tag.

| Snapshot | Path inside the snapshot | Tags |
| --- | --- | --- |
| A database, data | `db/<name>.sql` (plain SQL, uncompressed; restic compresses) | `bb`, `env:<ULID>`, `run:<run_id>`, `item:<item id>`, `kind:database`, `part:data` |
| A database, meta | `db/<name>.meta.json` | the same, with `part:meta` instead of `part:data` |
| One database of an item with `databases: "all"`, data and meta | `db/<name>/<database>.sql` and `db/<name>/<database>.meta.json` | as above, with `db:<database>` added; `forget` selects with `--tag item:<id>,part:<part>,db:<database>`, so every database keeps its own history |
| A bucket | `buckets/<name>/…` (the objects as files) and `manifest/<name>.jsonl` | `…`, `kind:bucket` (and `shard:<prefix>` when sharded) |
| The configuration | `config/env-snapshot.json`, and `config/env.dotenv` when secrets are on | `…`, `kind:config` |

A pinned recovery point has the tag `pinned` on each of its snapshots. `forget` runs once per item and part, selected with `--tag item:<id>[,shard:<prefix>][,part:<part>]` and with `--group-by ''`, always with `--keep-tag pinned --keep-last <last>` and the GFS policy. Grouping by tags would never forget anything, because every snapshot carries its own `run:` tag.

`db/<name>.meta.json`: `{"version":1,"engine":"postgresql","server_version":"16.4","extensions":[{"name":"vector","version":"0.8.0"}],"encoding":"UTF8","collation":"en_US.utf8","schemas":["public"],"bytes":5368709120,"roles":[{"name":"privasearch","grants":["CONNECT","CREATE"]}],"rows":{"public.documents":120332},"source":{"method":"native_export","backup_id":"…","backup_at":"…"},"tool":"pg_restore 17.2"}`. No passwords.

`manifest/<name>.jsonl`, one line per object: `{"key","size","last_modified","etag","checksum_algorithm","checksum","content_type","cache_control","content_disposition","content_encoding","metadata":{...}}`. Only objects whose `(size, last_modified, etag)` changed since the previous manifest get a new HEAD.

### The Recovery Kit at every destination

After every successful run the runner writes, at the root of each destination (next to the repository prefix), `RECOVERY.md` (the steps in plain language, generated from a template in `brewless/backup`) and `recovery.json` (schema `recovery.schema.json`). Neither holds a key or a password. On a bucket with Object Lock, the previous versions stay as versions; the current one is the newest.

## Reports to the control plane (signed webhook)

`POST BB_WEBHOOK_URL` with a JSON body and the same signature as Malware Protection:

- `X-Brewless-Timestamp: <unix seconds>`
- `X-Brewless-Signature: sha256=<hex HMAC-SHA256(secret, timestamp + "." + body)>`

The control plane refuses a timestamp more than 5 minutes from its own clock, and a body over 1 MiB. Because the runner resends late reports (see `unreported`), a resent report gets a fresh timestamp and signature; its `at` stays the time of the event. The control plane handles a report once per `(run_id, event)`: the same pair again is answered 204 and changes nothing. The runner retries a failed delivery 5 times with backoff (10 s, 30 s, 2 min, 5 min, 10 min), then leaves it in `unreported`.

Every report is `{"version": 1, "event", "environment", "run_id", "at", "data"}`. Schema `report.schema.json`.

| Event | When | `data` |
| --- | --- | --- |
| `run.started` | A run began | `{"command","trigger":"schedule"|"manual"|"cli"|"rollout","runner","job_run_id"}` |
| `run.finished` | A run ended, also when it failed | `{"command","status","started_at","finished_at","items":[…],"destinations":[…],"kit_hash","error"}` (below) |
| `run.refused` | The overlap guard, a plan for another environment, a version too new, an expired request, or a request the runner may not carry out (`invalid_request`: a `.` or `..` segment in a restore's `paths` or `prefix`) | `{"command","reason","running_run_id","request"}`; `reason` is `overlap`, `wrong_environment`, `version_too_new`, `expired_request` or `invalid_request`; `request` is set when the refused run was started for a request |
| `destination.tested` | `run test-destination` ended | `{"destination","ok","capabilities":{"put","get","list","delete","versioning","object_lock","lock_mode","multipart"},"error"}` |
| `restore.finished` | `run restore` or `run dump` ended | `{"request","status","target","bytes","objects","download":{"bucket","key","expires_at"},"variables":{"added","removed","changed","applied"},"error"}`; `variables` holds key names only |
| `key.handover` | `run recovery-key` made and encrypted a recovery key | `{"request","ciphertext","algorithm":"HPKE-MLKEM768X25519"\|"RSA-OAEP-256","key_ids":{"<destination ULID>":"<restic key id>"}}` |
| `key.removed` | `maintain --request` for a `remove-key` ended | `{"request","key_ids":{…},"error"}` |
| `key.rotated` | `run rotate-key` ended | `{"request","key_ids":{"<destination ULID>":"<restic key id>"},"replaced_key_ids":{…},"revision","error"}`: on success the new key files, the old runner key's files and the runner key secret's new version; on a failure `replaced_key_ids` is empty, `revision` null, and `key_ids` lists the key files already added (see "Keys") |
| `point.tagged` | `maintain --request` for a `pin` or `unpin` ended | `{"request","point","pinned","destinations":[…]}`, `destinations` a list of `{"id","status":"successful"|"failed","repository_id","repository_bytes","error"}`, the first fields of a `run.finished` destination. The control plane marks the point pinned or unpinned only when every destination is `successful` |

`run.finished.data.status` is one of `successful`, `partial`, `failed`. `verifying` is a state in `status.json`, not a report; `overdue`, `restoring` and `restore_verified` are the control plane's own (BL-388 §5.8).

An item in `run.finished.data.items`: `{"id","kind","name","status":"successful"|"failed"|"skipped","snapshot_ids":{"<destination ULID>":"<restic id>"},"bytes_read","bytes_added","files","fallback","started_at","finished_at","error"}`. An item with `databases: "all"` adds `databases`, one entry per logical database: `{"name","status":"successful"|"failed","snapshot_ids","bytes_read","bytes_added","fallback","error"}`. The item is `successful` only when every database is; otherwise it is `failed`, its `error` names the databases that failed, and the run is `partial`. Its own `snapshot_ids` are those of the main database (`database`), or of the first database that succeeded; its byte counts are the sums. A destination in `destinations`: `{"id","status","repository_id","repository_bytes","bytes_added","copied","checked","forgotten","error"}`.

An `error` is always `{"code","message"}`. `code` is one of: `config`, `plan`, `secret_missing`, `source_unreachable`, `source_denied`, `source_too_large`, `export_failed`, `export_timeout`, `dump_failed`, `destination_unreachable`, `destination_denied`, `destination_full`, `lock_failed`, `check_failed`, `copy_failed`, `deadline`, `abandoned`, `stale`, `internal`. `message` is English, for the console, and passes the scrubber; it never holds an object key, a row or a value.

A report never holds object contents, object keys, variable values or keys. It holds counts, sizes, times, resource names and restic ids.

## Requests from the control plane

For anything other than a scheduled backup, the control plane writes `requests/<request ULID>.json` into the state bucket and starts the `run` job (or `backup` for "Back up now") through `POST /serverless-jobs/v1alpha2/regions/{region}/job-definitions/{id}/start` with `args`, and records the Scaleway run id. Schema `request.schema.json`.

```json
{"version": 1, "id": "01mabc...", "environment": "01m4zwek...", "kind": "restore",
 "written_at": "...", "expires_at": "...",
 "restore": {"point": "run:59ee...", "destination": "01m9aaa...", "item": "01m50050fz9g3ap6az4zajqk2m",
             "paths": [], "target": {"kind": "serverless_database", "name": "privasearch-restore-0112", "external_id": "...", "credentials": "iam"},
             "overwrite": false}}
```

`kind` is `restore`, `dump`, `test-destination`, `recovery-key`, `rotate-key`, `remove-key`, `pin` or `unpin`. `rotate-key` carries `"rotate_key": {}` (no fields yet). `pin` and `unpin` carry `"pin": {"point": "run:<run_id>"}`; they and `remove-key` start the `…-maintain` job, the others `…-run` or `…-restore`.

The restore `target`:
- `id` (ULID, Brewless's own id of the target), `kind` (`bucket`, `serverless_database`, `managed_database`, `environment_variables`, `configuration`), `name`, `region`, `external_id`;
- `restore.database` (and `dump.database`): for an item with `databases: "all"`, the logical database to restore or dump. The runner selects the snapshots with `db:<database>`; without it, or with a database the point does not hold, the request fails with error `plan` and nothing is written. Naming a database for any other item fails the same way. For any other item it is absent;
- for a database, `database` and `credentials` as a plan item says them. For `secret` the control plane mounts the target's secret at `/secrets/db/<target id>` before it starts the run, as JSON `{"user","password","host","port","sslmode"}` (`host`, `port` and `sslmode` only for a Managed Database). With `environment` the runner signs in as the application's own user: it reads `DB_USERNAME` and `DB_PASSWORD` from the newest revision of the environment's secret (`target.secret`, its id) in the customer's account, and takes the host and port from the target (Serverless SQL by `external_id`; a Managed Database from `host` and `port`, which are not secret). The control plane never reads those values; the restore identity gets the same temporary `SecretManagerSecretAccess` on that secret as for a variables restore. `environment` is the default for a restore into a new database, so the restored data is owned by the application's user;
- for a bucket, `prefix` (optional; restore under it). Into the bucket the files came from, the control plane always sends a prefix that ends in `restore-<request id>/`, so nothing that stands is written over; the runner writes nothing outside `prefix` (it cleans each joined key and checks that it stays under the prefix). A `.` or `..` segment in `paths` or `prefix` makes the runner refuse the request (exit 4, `run.refused` with reason `invalid_request`) before it writes anything.

Targets are Scaleway resources in the environment's project in v1. A bucket at another provider is a download or plain rclone from the Recovery Kit; the API refuses it as a target.

A PostgreSQL restore runs `psql --single-transaction` and rewrites session `SET` statements in the dump to `SET LOCAL`, as `brewless db:import` does, because Serverless SQL pools sessions and a dump's empty `search_path` would otherwise leak to other connections. It also leaves out ownership and privilege statements (`ALTER … OWNER TO`, `GRANT`, `REVOKE`, `ALTER DEFAULT PRIVILEGES`) and `CREATE SCHEMA`/`COMMENT ON SCHEMA` for `public`, as `pg_restore --no-owner --no-privileges` would: what the restore makes belongs to the target's user, and on PostgreSQL 15+ only the database owner may change schema `public`.

**Variables and configuration.** Brewless never reads variable values, also not during a restore. A restore with target kind `environment_variables` compares the snapshot's `config/env.dotenv` with the environment's current secret revision in the customer's account and reports the key names that are added, removed or changed (`restore.finished.data.variables`, `applied: false`). Only after the console's confirmation does the control plane write a second request with `"apply": true`, `names` (the keys the customer chose) and `revision` (the secret revision the compare ran against). `target.external_id` is the environment's secret id. The runner then writes a new revision of that secret itself: a chosen name takes the snapshot's value, a chosen name the snapshot lacks is removed, and every other name keeps today's value. If the secret has a newer revision than `revision`, the runner refuses with error `stale` and writes nothing. After an apply, `variables` also carries `revision` (the new version number), `keys` (every name in the new revision) and `checksum` (sha256 hex of the dotenv content written), so the control plane records the revision as it does for `env:push`, without reading a value. Before an apply the control plane makes room under Scaleway's limit of 20 versions per secret, as `EnvironmentSecrets` does; the runner never deletes a version. A configuration restore is a `dump` of `config/env-snapshot.json`: it holds no values, so the control plane may read it, show the manifest diff and apply it through `ApplyManifest`. A `dump` of the variables to a bucket is not offered.

**Switching over** after a restore (a separate approval, not part of the restore) points the environment at the restored database or bucket. For a database it rewrites `DB_HOST`, `DB_PORT` and `DB_DATABASE` through the same path as a database failover (`DatabaseFailoverHandler`): the control plane writes a new revision of the environment's secret and holds its values in memory only for that write, never storing or logging them. That is the existing failover behaviour, outside the runner; moving it into the customer's account is a later step, not v1.

A database the restore makes inside a Managed Database instance grants privilege `all` to the application's user that Brewless made (`<app>_<env>`). A user the customer made themselves gets no grant from Brewless. A request past `expires_at` is refused. The runner deletes the request file when it is done. `overwrite: true` is only written after the console's double confirmation (BL-388 §5.9); the runner then also takes a fresh snapshot of the target before it writes.

## Keys

- **The runner key** is the restic password of every repository of the environment (each destination is its own repository with its own master key; the same password opens a key file in each). The first `backup` run makes it (32 random bytes, base64) when `/secrets/repository` is absent or blank (shorter than 32 characters after trimming), and stores it with `CreateSecretVersion` in `brewless-backup-<app>-<env>`, which the control plane made with one blank version, because Scaleway cannot mount a secret without one (see the IAM table for who can access it). The runner writes it before it initialises any repository, so a run that dies in between leaves a key without a repository, never the reverse.
- **The runner key's second copy** (v2, BL-401). Secret Manager is regional: a runner key kept only in the environment's region is lost with that region, and every repository with it. With `runner_key_mirror` in the plan, `backup` also writes the key to the secret of the same name and path in the mirror region (the primary repository's), after it has the key and only when the copy there is blank or another key. A failure to write it is logged and the backup goes on; the next run tries again. The runner never makes that secret and never deletes a version. Its condition on `resource.name` names a path, not a region, so the runner's rule already reaches the copy. The runner reaches that copy by the id in `runner_key_mirror.secret`, as it reaches the first by `BB_RUNNER_KEY_SECRET_ID`; it never lists or searches secrets.
- **The recovery key** is a second restic key file in every repository, with a password the runner makes and that only the customer keeps. The handover:
  1. The browser makes a key pair, keeps the private key in this page's memory only, and sends the public key and its algorithm to the control plane. Two algorithms:
     - `HPKE-MLKEM768X25519`: HPKE (RFC 9180, base mode) with the hybrid KEM MLKEM768-X25519, also called X-Wing (KEM `0x647a`), HKDF-SHA256 (`0x0001`) and AES-256-GCM (`0x0002`), info `brewless recovery key`, no AAD. The public key is the KEM's serialized key (1216 bytes), base64; the ciphertext is the encapsulated key (1120 bytes) followed by the sealed password, base64. The password stays secret while either X25519 or ML-KEM-768 holds, so a recording of the handover cannot be opened later with a quantum computer. The console uses it when the environment's runner knows it (runner 0.6.0 or later).
     - `RSA-OAEP-256`: RSA-OAEP (3072 bits, SHA-256) with WebCrypto, the private key a non-extractable `CryptoKey`, the public key SPKI, base64. For a runner from before 0.6.0, and for clients from before the hybrid KEM.
  2. The control plane writes a `recovery-key` request with that public key (`"recovery_key": {"public_key": "...", "algorithm": "HPKE-MLKEM768X25519", "replaces": ["<key id>"]}`), valid 30 minutes, and starts `run`. Without `algorithm` the runner reads `RSA-OAEP-256`.
  3. The runner makes a password (32 random bytes, base64url), adds it with `restic key add` to every destination's repository, encrypts it to the public key with the request's algorithm, and reports `key.handover` with the ciphertext, that algorithm and the new key ids. It does not write the plain password anywhere and keeps it in memory only for those calls.
  4. The control plane stores the ciphertext (at most 24 hours) and shows it once: the browser decrypts it, shows it with copy and download, and asks for 4 of its characters back. On confirmation the control plane deletes the ciphertext, records `recovery_key_confirmed_at` and, when `replaces` was given, writes a `remove-key` request for the old key ids.
  5. The command line (`brewless backup:recovery-key <env>`) does the same with a key pair it makes locally.

  A recovery key that is never confirmed is removed again after 24 hours by a `remove-key` request, so an unseen key never stays valid.
- **Rotation of the runner key** takes two requests, because adding a key file and writing the secret is the runner's work and removing a key file is the prune identity's (see "Identities"):
  1. The control plane makes room under the secret's limit of 20 versions, writes a `rotate-key` request and starts `run`. The runner first checks that the runner key it was started with is still the secret's newest version; if not (another rotation since the job started) it stops with error `stale` and changes nothing. It then makes a new password (32 random bytes, base64), adds it with `restic key add` to every destination's repository, and only when every destination has it stores it with `CreateSecretVersion` as the secret's new version. It reports `key.rotated` with the new key ids, the replaced ones (the old runner key's file per destination) and the new version number. If `CreateSecretVersion` gives an error, the runner reads the newest version back: when that already is the new password (the answer was lost, not the write), the rotation counts as done.
  2. On success the control plane writes a `remove-key` request for `replaced_key_ids` and starts `maintain --request` (prune identity, which mounts the secret's newest version, so it opens the repositories with the new key; it refuses to remove the key it opened with). Until then both passwords open every repository, so a job that mounted the old version before the rotation keeps working; the overlap guard keeps the remove-key from running while such a job runs.
  3. On a failure nothing is replaced and the secret keeps its old version. Key files already added are in `key_ids`: their password lived only in that run's memory, so they open nothing, and the control plane removes them with a `remove-key` request.

  The recovery key and the master key stay. Full rotation (a new master key) is `restic copy` to a new repository, v2 (BL-403).

## Retention and maintenance

These rules are part of the contract, because breaking them loses data:

1. `forget` only runs in `maintain`, and per item only on a destination whose newest `backup` run for that item succeeded and passed `check` (read from `runs/`); a `backup` run never forgets.
2. `--keep-last` is never below 3, and pinned snapshots are always kept.
3. `prune` only runs in `maintain`, on its weekly day, never in a run that had a failure, and per destination with that destination's policy.
4. Under Object Lock, `forget` and `prune` delete objects that then stay as noncurrent versions until the lock period ends; the space is freed only after that. The runner never asks for a governance bypass.
5. A secondary is only filled from a primary snapshot that passed `check`.

## Build context and disaster recovery

v2 (BL-401), behind `brewless.backup.disaster_recovery.enabled` in the control plane (off by default). A recovery point that is meant to rebuild an environment in another region needs the code of the release as well as its data: the image lives in a registry in the region that is gone, and the Git provider may be unreachable at the moment it matters. So the runner keeps the source of the live release as a snapshot of its own, the **build context**.

**Where the source waits.** Every deploy from the command line uploads its commit to the source bucket of the environment's project and region (`SourceStore`): bucket `brewless-source-<project12>-<region>`, key `source/<app slug>/<commit>.tar`, an uncompressed tar, without a lifecycle rule. The runner's IAM application already has `ObjectStorageObjectsRead` in the whole project, so it needs no new permission to read it. A release with `repository` set (the deploy button, a public repository) has no archive there: its source is that repository, and the plan says `build_context: null`.

**In `plan.json`.** With the flag on, the control plane adds `build_context` for the environment's active release when its archive is in the source bucket:

```json
"build_context": {"release": "01m4zx0r3e1ea5e0000000000a", "git_sha": "40f13e10683f", "region": "fr-par",
                  "bucket": "brewless-source-1f116b86341d-fr-par", "key": "source/privasearch/40f13e10683f.tar"}
```

Absent or `null`: the runner takes no build context. A runner that does not know the field ignores it (see "Versions").

**In the repository.** After the configuration snapshot, the runner streams the archive from the source bucket (`region`, `bucket`, `key`) into restic with `--stdin-filename build/<git_sha>.tar`, never through the local disk:

| Snapshot | Path inside the snapshot | Tags |
| --- | --- | --- |
| The build context | `build/<git_sha>.tar` (the archive as it was uploaded; restic compresses and deduplicates it against the previous release's) | `bb`, `env:<ULID>`, `run:<run_id>`, `item:<environment ULID>`, `kind:build`, `part:build`, `git:<git_sha>` |

The `item:` tag is the environment's ULID, as for the configuration, never the release's: `forget` groups by item and part (see "Inside a repository"), and a tag per release would make every release a group of its own that is never forgotten. A run that checks a snapshot against the plan expects part `""` for the configuration and part `build` for the build context, both under the environment's ULID.

**In the report.** The build context is an item result of its own in `run.finished.data.items`, kind `build`, name `build`, id the environment's ULID (not a `BackupItem`; the control plane keeps it with the run's items and marks no item). When the archive cannot be read the item fails with `source_unreachable` and the run is `partial`; the data items are not affected.

**In the Recovery Kit.** `recovery.json` lists the build context of each point among its snapshots (part `build`), and `configuration.build_context` describes the newest one: `{"git_sha","path","tags","bytes"}`. `RECOVERY.md` has a step "Build from the stored source": restore `build/<git_sha>.tar` with `restic dump`, unpack it and build the image from it, without the Git provider.

**Rebuilding.** `brewless dr:plan <env> --region=<region>` changes nothing. `dr:run` (operation `dr.rebuild`) makes a **new environment** in the target region next to the old one (`<env>-<region>`, for example `production-nl-ams`); the old environment stays as it is until the switch of DNS and CDN, which waits for an approval of its own. Not switching is the way back. The region of the old environment may be gone, its jobs and its Secret Manager with it, so the new environment gets backup jobs of its own in the target region, and its requests name the old environment's repository instead of a destination of their own plan:

```json
"repository": {"destination": {"id": "01m9aaa...", "role": "primary", "kind": "scaleway", "region": "nl-ams", "endpoint": "https://s3.nl-ams.scw.cloud",
                               "bucket": "brewless-backups-1f116b86341d-a1xnm9v2e1", "prefix": "repo", "path_style": false},
               "key": {"region": "nl-ams", "secret": "<id of the second copy of the old runner key>"}}
```

- `restore.repository` and `dump.repository` (schema `request.schema.json`, `foreign_repository`): a Scaleway destination only. The runner reads the key from that secret through the API (`AccessSecret` in `key.region`), adds it to the scrubber, and opens the destination with its own IAM key. A key it cannot read, or a blank one, fails the request with `secret_missing` and reads nothing. Snapshots are found by `run:` and `item:` as for every restore; the `env:` tag is the old environment's.
- The new environment's restore application gets, for the rebuild only, `SecretManagerSecretAccess` with `resource.name == "/brewless-backup-key/<app>-<old env>/brewless-backup-<app>-<old env>"`, and read on the old repository bucket through that bucket's policy (allow-only, so the control plane adds the new application next to the old ones). Both are taken away when the rebuild ends.
- The control plane restores the databases and buckets into new resources in the target region (`database_new` and `bucket` honour the requested region; outside fr-par a Serverless SQL Database becomes a Managed PostgreSQL instance DB-DEV-S), the build context with a `dump` of `build/<git_sha>.tar` to `source/<app slug>/<git_sha>.tar` in the source bucket of the target region (an upload key without `.zst` is written as it is, so the build reads it as any uploaded source) when it is not there yet, and then deploys `git_sha` to the new environment.

## Watching from the control plane

The hourly scheduler (:05) compares per environment the expected runs (from the plan's schedule) with what it heard: the webhook reports, `status.json` (read directly from the state bucket with Brewless's connection key, which may read the state bucket but not the repository), and `ListJobRuns`. No success within the schedule plus a grace of 3 hours means `overdue`, and a mail. Brewless never asks the application anything for this.

## Leaving

Brewless never deletes a repository bucket, a state bucket or a recovery key because a subscription ended or an environment was detached. Detaching offers two choices: the jobs keep running on their own (their reports then fail silently, and the customer pays the provider), or Brewless removes the jobs and the IAM applications and leaves the buckets and secrets. Removing the buckets is the customer's own act at Scaleway.

## Restore tests

A backup is only as good as its last restore. An environment whose policy has `restore_test.enabled` gets a restore test once a month, on `restore_test.day` (1–28), and the console's "Test now" or `brewless backup:test <env>` start one by hand (BL-402, BL-388 §5.11). Everything sits behind the control plane's `brewless.backup.restore_tests.enabled`; off, nothing below happens.

The control plane first estimates what the test costs (Serverless SQL compute and storage for the hours the test may take, the job's vCPU and memory seconds, and €0.01 per GB of the dump bytes in the Recovery Kit read across regions) and refuses above `restore_test.max_cost_cents` (default 200), naming the estimate. Then, per test:

1. **Identity.** The restore identity's key, its right to write (as for a restore), and for the test only `ServerlessSQLDatabaseReadWrite`, so it can sign in to the temporary databases as itself (`credentials: "iam"`). Taken back when the test ends, however it ends.
2. **Targets.** Per PostgreSQL item of the recovery point, a new Serverless SQL Database in `fr-par` named `brewless-restore-test-<env10>-<test10>` (`<test10>` the last 10 characters of the test's ULID; a second database of one test gets `-2`, `-3`). Nothing of the environment's own is a target: not its database, not its secret, not its buckets.
3. **Request.** `requests/<test ULID>.json` with `kind: "restore-test"`; the job `…-restore` is started with `run restore-test --request <id>`, as the restore identity.
4. **Report.** The runner reports `restore.tested`, then `run.finished`.
5. **Cleanup.** The control plane deletes the temporary databases and takes the grants back, also when the test failed, timed out or was cancelled. The hourly check removes any Serverless SQL Database whose name starts with `brewless-restore-test-` and that is older than 6 hours, writes that to the audit trail, and mails the owners when it found one.

```json
{"version": 1, "id": "01mat...", "environment": "01m4zwek...", "kind": "restore-test",
 "written_at": "...", "expires_at": "...",
 "restore_test": {"point": "run:59ee...", "destination": "01m9aaa...",
   "databases": [{"item": "01m5005...", "target": {"id": "01mat...", "kind": "serverless_database",
                  "name": "brewless-restore-test-…", "region": "fr-par", "external_id": "…", "database": "brewless-restore-test-…", "credentials": "iam"},
                  "expect_tables": ["migrations"], "row_tolerance_percent": 10, "row_minimum": 1000}],
   "buckets": [{"item": "01m5006...", "sample": 20, "max_object_bytes": 104857600}]}}
```

- `databases[].target` is a restore target (see "Requests from the control plane") and must be a `serverless_database` with `credentials: "iam"`, `external_id` and `database`. `expect_tables` are tables that must exist after the load; the control plane's framework adapter names them (Laravel: `migrations`). `row_tolerance_percent` (0–100) is how far an exact `count(*)` may lie from the estimate in the dump's meta; tables whose estimate is below `row_minimum` are not compared, because an estimate of a small table means little.
- `buckets[].sample` (1–100) is how many objects the runner reads back; `max_object_bytes` leaves larger objects out of the sample (0: no limit).

The runner, per database: loads the dump into its target exactly as a restore does (one transaction, session `SET`s made local), then checks
- `restore`: the load succeeded;
- `tables`: every `expect_tables` entry and every table named in the meta's `rows` exists;
- `rows`: per table whose meta estimate is at least `row_minimum`, the exact `count(*)` lies within `row_tolerance_percent` of the estimate;
- `extensions`: every extension of the meta is in `pg_extension`.

A MySQL item is reported `skipped` with reason `not_supported_yet`. Per bucket: it reads `manifest/<name>.jsonl` from the bucket's snapshot, picks up to `sample` objects at random (no larger than `max_object_bytes`), streams each with `restic dump` into a hasher (nothing is written to disk) and compares it: with the manifest's checksum where there is one; otherwise the MD5 with an ETag that is not a multipart ETag; otherwise only the size, with reason `size_only`. The `sample` check passes when every object read back matches.

The runner never drops, deletes or overwrites anything: not the temporary databases (the control plane removes them), not a bucket object, not a snapshot.

`restore.tested` data: `{"request","status","point","destination","items":[…],"error"}`. `status` is `successful` when every item passed or was skipped, `partial` when some failed, `failed` when all failed or the test could not start. An item: `{"id","kind","name","status":"passed"|"failed"|"skipped","checks":[…],"bytes","objects","seconds","error"}`; a check: `{"name":"restore"|"tables"|"rows"|"extensions"|"sample","status":"passed"|"failed"|"skipped","expected","actual","tables","reason"}`. `expected` and `actual` are counts (tables, rows, extensions or objects); `tables` names at most ten tables that failed the check. A restore test reports counts and table names only, never an object key or a row.

The control plane records the test as a run of kind `restore_test` with status `restore_verified` (every item passed or was skipped), `partial` or `failed`, and keeps the checks with the test. The console shows "Restore checked" apart from a successful backup.

## Application-consistent mode, change feed and key rotation

Additions of BL-403 (Backups v2, phase 11). Each is optional: a control plane that does not write the field or the request, and a runner that does not know it, behave as before. Each sits behind its own setting in the control plane, off by default.

### Application-consistent mode

A database dump is consistent in itself, but the application may write between the dump of one database and the next, and while its buckets are read (see BL-388 §5.2). In application-consistent mode the runner asks the control plane to put the application in maintenance mode while it takes the databases, so that nothing writes in between. Waking the application costs the customer money and stops visitors, so the customer switches it on per environment (`backup.consistent: true` in brewless.yml); the control plane writes it into the plan only while its setting `brewless.backup.consistent_mode.enabled` is on.

`plan.json` carries `"consistent": {"scope": "databases", "max_seconds": 1800}`, or nothing. `scope` is `databases` (maintenance mode from before the first database until after the last database) or `run` (until after the last bucket, before the configuration). `max_seconds` is the longest the application may stay in maintenance mode.

1. Before the first database item the runner sends the report `maintenance.down` with `{"scope","max_seconds"}`, signed as every report, once and without the retries of other reports. The control plane answers `200` with `{"maintenance": "down"}` once the application is in maintenance mode, or `{"maintenance": "refused", "reason": "..."}`. Any other answer, or none within 70 seconds, is a refusal.
2. While the application is down, the runner dumps every database directly (`dump`), also an item whose `method` is `native_export`: a native backup was made before the application went down and is not consistent with the rest. A database item taken while down has `"consistent": true` in its result.
3. When the scope ends, at `max_seconds` at the latest, and when the run ends in any way, the runner sends `maintenance.up` with `{"reason": "done"|"max_seconds"|"failed"}`; the control plane answers `{"maintenance": "up"}`. An item still running at `max_seconds` goes on, without `"consistent": true`.
4. `run.finished.data.maintenance` says how it went: `{"status": "down"|"refused"|"failed", "reason", "down_at", "up_at", "seconds"}`, or `null` without consistent mode. A refusal does not stop the backup: it is then an ordinary, crash-consistent backup, and the console says so.

Neither event goes into `unreported` or is resent: a late `maintenance.down` must never put an application down. The control plane acts on `maintenance.down` only when its `at` is less than 2 minutes old and the run has not finished, and on `maintenance.up` whenever it comes. It brings the application back by itself when it hears `run.finished` or `run.refused` of that run, `max_seconds` plus 2 minutes after it went down, and in the hourly watch. Maintenance mode is the framework's own (Laravel: `php artisan down` and `up` through the command route of `brewless/laravel`, the same route `brewless command` uses); it reaches every container only when the application keeps its maintenance state in a shared store (Laravel: `APP_MAINTENANCE_DRIVER=cache` with a database or Redis cache store). Without that variable the control plane refuses with reason `maintenance_not_shared`.

### Full key rotation

Rotating the runner key (see "Keys") replaces a key file; the repository's master key stays, so whoever copied the master key out of a repository keeps reading it. Full rotation makes a new repository with a new master key at every destination and copies every snapshot into it with `restic copy`. The old repositories stay where they are, untouched apart from one key file: Brewless never deletes a repository (see "Leaving"), and under Object Lock nobody can before the lock ends.

1. The control plane makes room under the runner key secret's limit of 20 versions, writes a `rotate` request with a new prefix per destination, `"rotate": {"destinations": [{"id": "<destination ULID>", "prefix": "repo-r20261203"}]}`, and starts `run rotate --request <id>` (the runner identity: it adds data and key files, and deletes nothing).
2. The runner checks, as for `rotate-key`, that the runner key it was started with is still the secret's newest version, or stops with `stale`. It makes a new password and, per destination in the plan's order: initialises the new repository under the new prefix with that password and the old repository's chunker parameters (`init --copy-chunker-params`), copies every snapshot of the environment into it (`restic copy`, pins and tags included), checks it (`check --read-data-subset`), and adds the new password as a key file to the old repository, so a job that still reads the old prefix after the secret changed keeps opening it.
3. Only when every destination succeeded, the runner stores the new password with `CreateSecretVersion` (a lost answer is read back, as for `rotate-key`) and reports `repository.rotated`: `{"request","status":"successful","revision","destinations":[{"id","old_prefix","new_prefix","status","repository_id","repository_bytes","snapshots","error"}],"key_ids":{"<destination ULID>":"<key id added to the old repository>"},"error":null}`.
4. The control plane then points each destination of the environment at its new prefix, writes `plan.json` at once, and asks for a new recovery key: the old recovery key opens only the old repositories.
5. On a failure the secret keeps its old version and the plan its old prefixes; `status` is `failed`, `revision` null. New repositories already made stay under their new prefix and are made again by the next rotation; key files already added to old repositories are in `key_ids`, and the control plane removes them with a `remove-key` request, as for `rotate-key`.

A backup that runs between step 3 and the control plane hearing `repository.rotated` writes into the old repository, which the new password opens; it is not in the new one. The report is resent like every report until it arrives.

### Change feed

A bucket of millions of objects takes hours to walk, even when restic reads nothing new. Object Storage writes one line per request to Cockpit, kept 7 days (see the malware runner's contract, "What Scaleway can and cannot do"); the runner reads it to know what changed since a bucket's newest snapshot. The customer switches it on per environment (`backup.change_feed: true`); the control plane writes it into the plan only while its setting `brewless.backup.change_feed.enabled` is on, and then also gives the runner identity `ObservabilityReadOnly` in the environment's project.

`plan.json` carries `"change_feed": {"items": ["<bucket item ULID>", …], "full_weekday": 0}`, or nothing. For each listed bucket on every day but `full_weekday` (0 is Sunday, in the plan's timezone):

1. The runner takes the time of the bucket's newest snapshot (of its root shard when sharded) and reads the Object Storage log of that bucket from 10 minutes before it until 30 seconds ago: every successful `PutObject`, `CopyObject`, `CompleteMultipartUpload`, `PostObject`, `DeleteObject`, `DeleteObjects`, `PutObjectTagging` and `PutObjectAcl`. The shard of a key is its top-level prefix.
2. Nothing changed: the bucket is **carried**. No snapshot is made; the item's result is `successful` with the newest snapshot's id, and `"change_feed": {"mode": "feed", "carried": true, …}`. A recovery point without a snapshot of a bucket stands on that bucket's newest snapshot not later than the point.
3. Something changed in a sharded bucket: the root shard, which holds the manifest of the whole bucket, and every shard something changed in are read; the other shards are carried. The root shard's snapshot gets a tag `carry:<shard>` for each carried shard, and a restore of the point adds each carried shard's newest snapshot not later than the point. An unsharded bucket with any change is read whole.
4. The bucket is read in full, with `"mode": "full"` and a `reason`, on `full_weekday` (`reconcile`), when it has no snapshot yet (`first`), when its newest snapshot is older than the log keeps (`log_window`), when the log cannot be read (`log_unreadable`), or when a line names no key, such as a form upload or a multi-object delete (`unknown_key`).

`maintain` keeps, for a bucket of the change feed, every snapshot within the daily retention plus 7 days (`--keep-within`), so a recovery point at the end of its retention still finds the snapshot it was carried from. Pinning a point pins the snapshots made in its run; a carried bucket's snapshot is kept by retention, not by the pin, so pin a point taken on the full weekday to keep everything of it.
