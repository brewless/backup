# Backups (BL-388): threat model

A review of BL-388 §8 against the contract in `contract.md`, written 1 December 2026 for phase 1 (BL-393). Each threat has an id that the runner's and the control plane's tests refer to. "Residual" is what stays true after the mitigation, and is said in the documentation. Phase 6 (BL-398) reviews this again before the pilot, with the pentest of the webhook and the restore endpoints.

## What is worth protecting

| Asset | Where it lives | Who may read it |
| --- | --- | --- |
| Backup data (dumps, objects, dotenv) | restic repositories in the customer's buckets, encrypted | The runner, the restore application, the holder of the recovery key |
| The runner key | Customer's Secret Manager, `brewless-backup-<app>-<env>` | The runner application. Brewless technically can, through its connection key (see T-K2) |
| The recovery key | Only with the customer, after the handover | The customer |
| The webhook secret | Customer's Secret Manager and Brewless's database (encrypted) | The runner and the control plane |
| The plan and configuration snapshot | State bucket, readable to the runner | Holds names and settings, no values |
| Reports and run history | Brewless's tenant database | Members of the organisation, Brewless staff |

## Who might attack

- **A1** Someone with the application's own storage key (a compromised application, a leaked `.env`).
- **A2** Someone with the runner's key (a compromised runner image or job).
- **A3** Someone with an admin key of the customer's Scaleway account, or the account itself.
- **A4** Someone with Brewless's connection key for the customer, or inside Brewless.
- **A5** Someone on the internet who finds the webhook or the console endpoints.
- **A6** A compromised supply chain: a dependency of the runner, the base image, ghcr.io.

## Threats and what answers them

| Id | Threat | Actor | Mitigation in the contract | Residual |
| --- | --- | --- | --- | --- |
| T-D1 | Delete or overwrite the backups | A1 | The repository bucket's policy allows only the runner and restore applications and the owner; the app key is not among them | None for A1 |
| T-D2 | Delete the backups with the runner key (ransomware that took the runner) | A2 | Object Lock: deletes become delete markers, versions stay until the lock ends; the runner never asks for a governance bypass. Since phase 6 the repository bucket's policy lets the runner delete only under `repo/locks/` and `repo/.brewless-test/`; `forget`, `prune`, pin, unpin and `remove-key` run as the separate prune application in the `maintain` job, whose key sits in `/brewless-backup-prune/`, outside the runner's Secret Manager condition | On a Bunny secondary, which has one password, the runner can still delete. See T-D5 for overwrites |
| T-D5 | Overwrite packs or index files with the runner key (it may still put objects) | A2 | The repository is versioned: an overwrite leaves the old version, which Object Lock keeps until the lock ends; restic checks every file against its id, so `check` and the next `maintain` fail loudly instead of pruning on bad data | Without Object Lock (`lock_mode: none`) the old versions expire after the lock days plus one (38 by default), so an unnoticed overwrite is lost after that. A bucket policy cannot refuse an overwrite of an existing key |
| T-D6 | Use the backup identities' project-wide Object Storage rights on the application's own buckets | A2 | Scaleway IAM cannot narrow a permission set to one bucket; the repository and state buckets have allow-only policies that narrow the backup identities there | A bucket without a policy of its own (the application's data buckets) can be written and emptied by the runner and the prune key, which need write and delete for their own buckets. A source bucket with versioning keeps the old versions |
| T-D3 | Delete the backups as account admin | A3 | Compliance mode, chosen per environment, refuses even the owner; a secondary at another provider and account | Under Governance (the default) an admin can delete with bypass. Said plainly in the scenario matrix |
| T-D4 | Lose the primary region or provider | none | Primary in another region; secondary at another provider through `restic copy` | Bunny is never immutable |
| T-C1 | Read backup data from a bucket | A1, anyone with read on the bucket | restic encrypts client-side (AES-256-CTR + Poly1305); bucket policy keeps A1 out | Sizes and object counts of the encrypted packs are visible |
| T-C2 | Read backup data as Brewless | A4 | Brewless never holds a key in its database; reports carry no contents; restores run in the customer's account | Brewless creates the job and could read the runner key from Secret Manager. Documented; no "zero-knowledge". Opt-out for secrets in the backup (`backup.secrets: false`) |
| T-C3 | Read the recovery key during the handover | A4, A5 | Encrypted to a key pair the browser made, non-extractable; Brewless stores only ciphertext, at most 24 h, deleted on display | Whoever controls the console's JavaScript at that moment could swap the public key. That is the same trust as signing in |
| T-C4 | Read variable values during a restore | A4 | A variables restore runs in the customer's account: the runner reports only the key names that differ and, after confirmation, writes the new secret revision itself; no variables dump is offered | The restore identity, and the runner during an overwrite with the environment's credentials, can read and write the environment's secret while that restore runs. A switch-over writes the database variables through the failover path, which holds values in Brewless's memory for that write |
| T-K1 | Steal the runner key from a log or report | A4, A5 | Scrubber on stdout and stderr; the password is a mounted file, never a variable in a report; error messages pass the scrubber; a test feeds known secrets through every path | Logs at Scaleway Cockpit belong to the customer |
| T-K5 | Use a temporary Secret Manager rule to read other secrets of the project | A2 | Found in the phase 6 review: during a variables restore, or an overwrite with `credentials: "environment"`, the restore or runner application got `SecretManagerSecretAccess` with `resource.name.startsWith("/brewless/")`. Every secret Brewless keeps in the project sits in that one `/brewless` folder: other environments' variables, edge and ops secrets, and `brewless-build-registry-key`, which holds Brewless's connection secret key. Since phase 6 the condition names only the environment's own secret (`resource.name == "/brewless/<app>-<env>-env"`) | Unverified at Scaleway like every condition here; checked on the first provisioning against Brewless's test account |
| T-K2 | Use Brewless's connection key to read the runner key | A4 | The runner application's policy narrowed by a resource-level condition to the `/brewless-backup/` secret path (unverified until the first provisioning); audit entry for every Brewless call that touches backup secrets | Scaleway requires `SecretManagerSecretAccess` for the job's creator, so the condition cannot exclude Brewless entirely. Stated in the security docs |
| T-K3 | Lose every key | none | The recovery key handover asks for 4 characters back; reminder mail until confirmed; an unconfirmed key is removed after 24 h, so no false sense of safety | Losing both keys makes the backups unreadable. Said in the console and the docs |
| T-K4 | Abuse the database user the runner backs up with | A2, A4 | A separate user `brewless_backup` with read-only rights per Managed Database; its password only in the customer's Secret Manager (`…-db-<item10>`), mounted as a file for the runner; never in the plan or a report | Someone with the runner's identity can read the database, which a backup needs anyway |
| T-W1 | Forge a report (mark a failed backup successful) | A5 | HMAC-SHA256 over timestamp and body with a secret per environment; 5-minute window; 1 MiB limit; idempotent on `(run_id, event)` | A forged report needs the secret. The watchdog also reads `status.json` and `ListJobRuns`, so a forged success without a real run shows up as a mismatch |
| T-W2 | Replay an old report | A5 | The 5-minute window and the `(run_id, event)` key | None |
| T-W3 | Swamp the webhook | A5 | Throttle per environment, like `malware-webhook`; the route has no session | None worth more |
| T-R1 | Restore over production by mistake or on purpose | A member, A4 | The default target is a new resource; overwrite needs the console's double confirmation and makes a snapshot of the target first; every restore is an operation with audit entries; re-authentication in phase 6 | A member with the right to restore can still choose overwrite |
| T-R2 | Exfiltrate data through a restore or a download | A member | Downloads are presigned links in the customer's own bucket, 1 hour; restores write only to targets Brewless made for the request; audit | A member may legitimately download data. That is the role's right |
| T-P1 | A request file in the state bucket is altered | A1, A2, A3 | The runner only acts on requests that the control plane also announces through `args` when it starts the job, and refuses expired ones. Since phase 6 the state bucket's policy lets only Brewless's connection key write `requests/` | An account admin (A3) can still write there |
| T-P3 | Rewrite `plan.json` to steer `maintain` (a retention of `last: 3` and nothing else makes it forget everything older) | A1, A2 | Since phase 6 the state bucket has an allow-only policy: only Brewless's connection key writes `plan.json` and `env-snapshot.json`; the runner, restore and prune applications write only what they report, per environment prefix; the application's own storage key is not in it | An account admin (A3) and Brewless (A4) can still rewrite the plan. `last` is never below 3 in the runner either |
| T-P2 | A plan points the runner at another environment's data | A4 bug | The runner refuses a plan whose `environment` is not its own; the runner's IAM application is scoped to its project | Two environments in one project share the runner application (one per project) |
| T-S1 | A poisoned runner image | A6 | Built in public CI, signed (cosign keyless), SBOM and SLSA provenance, grype on Critical; pinned digest; restic and rclone verified by checksum and signature; image mirrored into the customer's registry | A compromised maintainer account can still publish; the digest pin means it only spreads with a Brewless release |
| T-S2 | ghcr.io unavailable during recovery | none | Mirror in the customer's registry; binaries in GitHub Releases; plain restic works | None |
| T-G1 | Personal data stays in backups after an erasure request | none | Retention limited and documented; erasure log recommended to re-apply after a restore | Immutable copies cannot be erased before the lock ends. Documented (BL-388 §5.7) |
| T-G2 | Backups leave the EU | Customer choice | EU regions by default; a non-EU secondary needs an explicit confirmation | The customer may choose it |
| T-L1 | Object keys or values in Brewless's database | A4 | Reports carry counts, sizes, names of resources and restic ids only; schema `report.schema.json` has no field for an object key | Resource names (bucket and database names) are stored, as everywhere in Brewless |

## Checks this asks of the next phases

- Phase 2 (runner): a scrubber test with known secrets through stdout, stderr, errors and reports (T-K1); the overlap guard and plan refusal (T-P2); Object Lock behaviour against MinIO in both modes (T-D2, T-D3); signed and checksummed tool downloads (T-S1).
- Phase 3 (control plane): webhook tests for a bad signature, an old timestamp, a replay and an oversized body (T-W1, T-W2); the bucket policy on the repository bucket excludes the app key and the connection key (T-D1, T-C1); audit entries for every backup mutation; the effective policy never writes `last` below 3.
- Phase 5 (restore): the default target is new; overwrite only with the double confirmation and a snapshot first (T-R1).
- Phase 6: the separate `backup-prune` application (T-D2), re-authentication for destructive actions (T-R1), the pentest of the webhook and the restore and download endpoints, and a second review of this document (below).
- First provisioning against Brewless's test account: whether the Secret Manager conditions hold (T-K2, T-K5), whether Scaleway accepts a list of principals in one bucket policy statement and refuses the runner's delete outside `repo/locks/` (T-D2), and whether removing a job's secret binding works as the control plane calls it.

## Review of the IAM grants (phase 6, BL-398)

Every grant the control plane makes for backups, checked against the contract and least privilege on 2 December 2026. "Changed" lists what phase 6 changed in the code; the rest stays, for the reason given.

| Identity | Grant | What needs it | Verdict |
| --- | --- | --- | --- |
| Runner | `ObjectStorageBucketsRead`, `ObjectStorageObjectsRead` over the project | Reading the sources and the state | Needed. IAM cannot narrow it to buckets (T-D6) |
| Runner | `ObjectStorageObjectsWrite`, `ObjectStorageObjectsDelete` over the project | Writing the repository and its reports; deleting restic's locks, the destination test object, `runs/`, `handover/`, `requests/` | Needed at the IAM level. **Changed:** the repository bucket's policy now keeps its deletes to `repo/locks/*` and `repo/.brewless-test/*`, and the new state bucket policy keeps its writes to `status.json`, `runs/`, `kit/`, `handover/` |
| Runner | `ServerlessSQLDatabaseReadOnly`, `RelationalDatabasesReadOnly` | Dumps and exports | Needed; read-only |
| Runner | `SecretManagerSecretAccess`, `SecretManagerSecretCreate` with `resource.name.startsWith("/brewless-backup/")` | Storing the runner key on the first run | Kept. It also reaches the restore key and the secondary destinations' credentials in the same folders, so a stolen runner key gives the restore's rights, which are narrower than its own outside a running restore. **Changed:** the prune key is now outside it, in `/brewless-backup-prune/` |
| Runner, during an overwrite | `SecretManagerSecretAccess`, `SecretManagerSecretCreate` on the environment's secret | Signing in as the application | **Changed:** narrowed from the whole `/brewless` folder to the one secret (T-K5) |
| Runner | Repository bucket policy: get, put, list, multipart, Object Lock read | Backing up, `restic copy`, the Recovery Kit | **Changed:** `s3:DeleteObject` removed from the general statement |
| Prune (new) | `ObjectStorageBucketsRead`, `ObjectStorageObjectsRead`, `ObjectStorageObjectsWrite`, `ObjectStorageObjectsDelete` over the project; no Secret Manager | `forget`, `prune`, `check`, tag changes, `restic key remove`, reports | The minimum for `maintain`. Its job's secrets are mounted by Scaleway, so it needs no Secret Manager rights of its own |
| Prune | Repository bucket policy: get, put, delete, list, multipart, Object Lock read | The same | Needed; the only identity that deletes there |
| Prune | State bucket policy: read its environments, put `status.json` and `runs/`, delete `requests/` | Reports | As the contract says |
| Restore | `ObjectStorageBucketsRead`, `ObjectStorageObjectsRead` over the project; repository bucket policy read only, versions included | Restores and downloads | Needed |
| Restore, during a restore | `ObjectStorageObjectsWrite`, `ObjectStorageObjectsDelete` over the project, taken back when the restore ends | Writing the target, its status and reports, removing the request | Kept: IAM cannot narrow it to the target. The repository bucket's policy keeps it out of the backups, and the state bucket's keeps it to `status.json`, `runs/`, `kit/` and `requests/` |
| Restore, during a variables restore | `SecretManagerSecretAccess`, `SecretManagerSecretCreate` on the environment's secret | Comparing and writing the variables | **Changed:** narrowed from the whole `/brewless` folder to the one secret (T-K5) |
| Brewless's connection key | Repository bucket policy: get and put the bucket's policy, lifecycle, Object Lock and versioning; no object actions | Provisioning again | Kept. Whoever holds it can put a new policy or a short lifecycle; under Object Lock the locked versions stay. That is A4's standing power over the account, not a backup grant |
| Brewless's connection key | State bucket policy: everything | Writing plans and requests, reading status, runs and the kit, deleting handovers | Needed; **changed:** it is now the only writer of `plan.json`, `env-snapshot.json` and `requests/` |
| Application's storage key | Nothing on either bucket | None | **Changed:** before phase 6 it could write the state bucket, which had no policy (T-P1, T-P3) |

