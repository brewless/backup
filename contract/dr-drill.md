# Runbook: the first DR drill, Brewless test to nl-ams (BL-398, BL-441)

The acceptance of BL-398 asks for one full disaster recovery drill **by hand** to nl-ams, within the measured RTO. This runbook is that drill for Brewless's own `test` environment. Its backups run in fr-par and go to the repository bucket in nl-ams (contract, "Names"). The drill pretends fr-par is gone and rebuilds the environment's data and code in nl-ams from the backups alone.

> [!WARNING]
> Nothing in this runbook runs without Jasper's go. It makes resources in the Brewless Scaleway account (nl-ams), reads the backups with the recovery key, and costs money while it runs. It never writes to the test environment itself, to its backup buckets or to production.

## What the drill proves, and what it does not

**It proves that:**
- the recovery key and the Recovery Kit alone open the repository in nl-ams, without fr-par's Secret Manager, the runner key or Brewless;
- the newest recovery point holds a database, the files bucket, the configuration and (with disaster recovery on) the build context that can be put back;
- the time this takes by hand (RTO), and how old the data is (RPO).

**It does not prove:**
- `dr:run`. `brewless dr:plan` exists (read only); the automated rebuild does not yet. The drill is the manual path that `dr:run` will automate later.
- a DNS or CDN switch. The rebuilt copy is reached on its own address and is never put in front of visitors.
- production. Production gets its own drill after the 28-day pilot.

## Before the day (checks, nothing is made)

Each item must be true before the drill starts. Write the answers into the drill log (below).

1. **Backups run.** On test's Backups tab: status active, the last run `successful`, no item `failing`. With the API: `brewless backup:status test`.
2. **What is in the backup.** The `brewless.yml` of test says its database is a Managed Database "the control plane does not list as a resource of the environment". Check in the plan (`brewless backup:status test`, or `plan.json` in the state bucket) **which items** are in the backup:
   - Is the central database in it? If it is not, the drill can restore only the files bucket and the configuration. Stop, and decide with Jasper whether to add the database to the backup first.
   - The tenant databases of the organisations on test: are they in it, and how?
3. **The recovery key exists and is stored.** `recovery_key_confirmed_at` is set (the Backups tab shows no recovery key banner), and the key is in the team's password manager. Without it, the drill tests the runner key instead, which does not prove the point.
4. **The Recovery Kit.** Download it (`brewless backup:kit test`, or the Backups tab) and keep `recovery.json` and `RECOVERY.md` next to this runbook's log.
5. **The tool.** Download `brewless-backup` of the pinned runner version from the releases of brewless/backup, and check it with `cosign verify-blob` as in `resources/docs/en/backups/recovery-kit.md`. Also install `restic`, `rclone` and `psql`.
6. **Keys for the drill.** An IAM key that may:
   - read the repository bucket in nl-ams (`brewless-backups-<project12>-<env10>`);
   - make a Managed PostgreSQL instance, a bucket, a container namespace and a registry namespace in nl-ams.

   Its own temporary application, deleted after the drill. **Never** the runner, prune or restore application of test.
7. **The secrets of the application.** Secrets are not in the backup by default (`backup.secrets` is off since 2 December 2026). The drill needs the values of test's variables from somewhere other than fr-par's Secret Manager. Decide where they come from (the team's password manager) and note it: that is a real dependency of a DR.
8. **Disaster recovery on?** The build context is only in the backup with `brewless.backup.disaster_recovery.enabled`. Without it, the code comes from GitHub at the release's commit. Note which applies.
9. **`brewless dr:plan test --region=nl-ams`.** It reads only. Keep its output: the recovery point, where each resource would land (outside fr-par a Serverless SQL Database becomes Managed PostgreSQL DB-DEV-S), the estimate and the steps.

## The drill

Keep the log as you go: every step with its start and end time (UTC).

### 0. Start the clock

- `T0` = now. Pick the recovery point: the newest successful run in the kit (`brewless-backup recover --kit recovery.json snapshots`). The RPO is `T0` minus that run's time.
- From here on, act as if fr-par does not answer. Use nothing in fr-par: not its Secret Manager, not the runner key, not test's database or bucket.

### 1. Open the repository with the recovery key

```bash
export AWS_ACCESS_KEY_ID=<drill key>
export AWS_SECRET_ACCESS_KEY=<its secret>
export RESTIC_PASSWORD_FILE=./recovery-key.txt   # from the password manager, deleted after the drill
brewless-backup recover --kit recovery.json snapshots
brewless-backup recover --kit recovery.json check
```

`check` reads 5% of the repository. Both must succeed. If they fail, stop and record why.

### 2. Make the targets in nl-ams

All targets are new, each named `drill-<date>-…`, so cleaning up later is a search for one prefix:
- a Managed PostgreSQL instance DB-DEV-S, the same PostgreSQL major as the backup's `meta.json`, and an empty database per database in the backup;
- a bucket for the files;
- a registry namespace and a Serverless Containers namespace.

### 3. Put the data back

For every database in the backup:

```bash
brewless-backup recover --kit recovery.json database <name> --point run:<run id> \
  --psql "postgresql://<user>@<drill host>:5432/<db>?sslmode=require"
```

For the files:

```bash
brewless-backup recover --kit recovery.json bucket brewless-eu-test-files --point run:<run id> \
  --to s3://drill-<date>-files/ --to-endpoint https://s3.nl-ams.scw.cloud --to-region nl-ams
```

Then the configuration:

```bash
brewless-backup recover --kit recovery.json config --point run:<run id> --target-dir ./config
```

### 4. Check the data

- **Databases:** compare row counts of the largest tables, and of `organisations`, `users`, `releases` and `audit` entries, with what the run reported (`run.finished`, the Backups tab history). With fr-par "gone", the run's own figures are the reference. Afterwards, outside the clock, compare against the live test database too.
- **Files:** compare the object count and total size with the run's `bytes_read`, and open three random objects.

### 5. The code and a running copy

1. **The code:**
   - With a build context: `restic dump` of `build/<git_sha>.tar` from the recovery point (the step "Build from the stored source" in `RECOVERY.md`), then unpack it.
   - Without: check out `<git_sha>` from GitHub (and note that DR then depends on GitHub).
2. **The image:** build it with the repository's `Dockerfile` and push it to the drill registry in nl-ams.
3. **The container:** start it in the drill namespace, with:
   - the variables from step 7 of the preparation;
   - `DB_*` pointing at the drill database;
   - the files bucket set to the drill bucket.

   No custom domain, no bunny.net.
4. **Smoke test:** by hand, on the container's own address:
   - the marketing home page;
   - signing in to the console of one organisation (only possible if mail works from nl-ams; otherwise note it);
   - one environment's page.

`T1` = the moment the smoke test passes. **RTO = T1 − T0.**

### 6. Stop the clock and write it down

Record in the log:
- `T0`, `T1`, the RTO, the RPO;
- the steps that took longest;
- everything that needed fr-par after all, or needed knowledge that is not in the kit, this runbook or `RECOVERY.md`.

Each such dependency is a finding.

## Cleaning up (same day)

Delete everything named `drill-<date>-…`:
- the Managed PostgreSQL instance;
- the bucket;
- the container and its namespace;
- the registry namespace;
- the drill IAM application and its key.

Delete `recovery-key.txt` and the restored files on the laptop (`./config`, dumps).

**Never** delete or change anything in the repository bucket or the state bucket. Check afterwards that test's next scheduled backup is still `successful`.

## The drill log

Write it to the Cody issue BL-398 as an internal note:

| | |
| --- | --- |
| Date, who | |
| Recovery point (run id, time) | |
| T0 / T1 (UTC) | |
| RPO / RTO | |
| Items restored (name, rows or objects, compared with) | |
| Build context or GitHub | |
| Where the secrets came from | |
| Findings (each a Cody issue) | |
| Cleaned up (yes/no, what is left) | |
| Cost (Scaleway, from the billing of that day) | |

The RTO measured here becomes the "measured RTO" in BL-398's acceptance. Run the production drill against it after the pilot.

## Attempts

### 2 December 2026, 18:00 CET: stopped at check 1, nothing restored

Jasper gave the go for the drill. It stopped at the first check, before anything was made or read.

- `brewless backup:status test` (CLI 1.9.0) answered: "Backups by Brewless are off for test."
- `brewless backup:list test` answered: "test has no recovery point yet."

With no recovery point there is nothing to restore, so checks 2 to 9 and the drill itself were not run:
- no resource was made in nl-ams;
- nothing was read with the recovery key;
- nothing needed cleaning up.

No RTO was measured.

**What it needs before the next attempt:**
1. **Backups on for test** (console, Backups tab, or `backup:` in brewless.yml followed by `brewless deploy test`), and the setup provisioned. The pilot notes on BL-398 expected this ("provision again, run Back up now"); the control plane that answers the CLI says it has not happened yet.
2. **At least one `successful` run.** Then check 2 first: is test's Managed Database in the plan at all?
3. **A confirmed recovery key** (check 3) and **a drill key for nl-ams** (check 6).

### 2 December 2026, 18:25 CET: switching backups on for test, blocked

Read only, through the CLI's API:
- **Setup:** test's setup is `active` (set up 16:21, last report 16:23), with no successful run yet.
- **Switch:** test's own policy says `enabled: false`.
- **What is in the backup:** only the bucket `brewless-eu-test-files`.

The Managed Database of test is **not** in the backup (check 2 fails), because it is not a resource of the environment. A drill can only restore the files and the configuration until it is.

Switching backups on through the API was refused by the permission check of the session running the drill. Nothing was changed. Jasper switches it on in the console, or gives that session permission.

### 2 December 2026, 21:04 CET: a backup of leo-club-meppel production failed (runner v0.2.0)

A "Back up now" for the application Leo club website (organisation coding-agency, production) ended **failed** with `secret_missing`. The runner looked its key up with `GET /secrets?name=`, and the Secret Manager condition on the runner's identity refuses that call.

The fix is brewless/backup#8: the runner reaches its key by `BB_RUNNER_KEY_SECRET_ID` instead. It ships with runner v0.3.0. No DR drill was possible from this run.
