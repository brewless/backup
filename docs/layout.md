# Repository layout

`layout` 1, as recorded in `recovery.json`. Every runner release reads every older layout. CI proves it by restoring the fixture repositories in `testdata/fixtures/` (one per release) with the current binary.

## Destinations

Each destination is its own restic repository (format 2, zstd) at `s3:<endpoint>/<bucket>/<prefix>`. `RECOVERY.md` and `recovery.json` live at the parent of the prefix: the bucket root for a single-segment prefix such as `repo`.

Every repository of an environment opens with the **runner key**, and, after the handover, with the customer's **recovery key**: two key files over one master key per repository (three for a while after `run rotate-key`, until the old runner key's file is removed).

### Who deletes what

| Under the prefix | Written by | Deleted by |
| --- | --- | --- |
| `config`, `keys/`, `data/`, `index/`, `snapshots/` | the runner (`backup`, `run`, `restic copy`); `maintain` for a tag change | `maintain` only, as the prune identity: `forget` (`snapshots/`), `prune` (`data/`, `index/`), pin and unpin (`snapshots/`, a tag change writes a new snapshot file and removes the old one), `remove-key` (`keys/`) |
| `locks/` | restic, in every command | restic, in every command: one of the two places the runner may delete |
| `.brewless-test/<run id>`, `….multipart` | `run test-destination` | the same run, right after: the other place the runner may delete |

The repository bucket's policy enforces the runner's part. On a Bunny Storage secondary it cannot: a storage zone has one password, which the runner and `maintain` share.

## Snapshots

All snapshots have host `brewless-backup` and these tags: `bb`, `env:<environment ULID>`, `run:<run id>`, `item:<item ULID>`, `kind:<kind>`. A **recovery point** is the set of snapshots that share a `run:` tag.

| Snapshot | Tree | Extra tags |
| --- | --- | --- |
| Database, data | `/db/<name>.sql` (plain SQL) | `kind:database`, `part:data` |
| Database, meta | `/db/<name>.meta.json` | `kind:database`, `part:meta` |
| One database of an instance with `databases: "all"` (BL-398) | `/db/<name>/<database>.sql` and `.meta.json` | as above, plus `db:<database>` |
| Bucket | `/buckets/<name>/<key>` for every object, `/manifest/<name>.jsonl` | `kind:bucket` |
| Bucket, sharded | root shard: top-level objects and the manifest; one snapshot per top-level prefix `/buckets/<name>/<prefix>/…` | `shard:/`, `shard:<prefix>/` (a comma in a prefix is written `%2C`) |
| Configuration | `/config/env-snapshot.json`, `/config/env.dotenv` (when secrets are included) | `kind:config`, `item:<environment ULID>` |
| Before an overwriting restore | `/db/<target>.pre-restore.sql` | `pre-restore` |
| Pinned | any of the above | `pinned`, added and removed only by `maintain --request` |

restic records the absolute path it read in a snapshot's `paths` (for example `/var/lib/brewless-backup/src/buckets/<name>`). The tree inside the snapshot holds the relative layout above. Tools match on the tree, or on the part of a path from `/db/`, `/buckets/`, `/manifest/` or `/config` on.

## Manifest lines

`manifest/<bucket>.jsonl`, one object per line, in key order:

```json
{"key":"img/logo.png","size":5120,"last_modified":"2026-12-01T10:00:00Z","etag":"9b2c…","checksum_algorithm":null,"checksum":null,"content_type":"image/png","cache_control":null,"content_disposition":"inline; filename=\"logo.png\"","content_encoding":null,"metadata":{"owner":"jasper"}}
```

## meta.json

```json
{"version":1,"engine":"postgresql","server_version":"16.4","extensions":[{"name":"vector","version":"0.8.0"}],"encoding":"UTF8","collation":"en_US.utf8","schemas":["public"],"bytes":5368709120,"roles":[{"name":"app","grants":["CONNECT","LOGIN"]}],"rows":{"public.documents":120332},"source":{"method":"dump","backup_id":null,"backup_at":null},"tool":"pg_dump 18.7","format":"plain"}
```

A native export cannot know extension versions or row counts; it sets them to null and -1 and says so in `warnings`.

## Changing the layout

A change that an older runner could not read raises `layout`. The new runner must still read every older layout. Add a fixture of the release that introduces it (`BB_IT_WRITE_FIXTURE=vX.Y.Z scripts/it.sh -run TestWriteFixture`).
