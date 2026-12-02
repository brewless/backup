# Measurements

Runs of `scripts/it.sh` with `BB_IT_MEASURE=1` against the local MinIO, in a podman VM (16 GB). They show how the runner scales, not what Scaleway will do: there, every request crosses a network. The raw lines go to `test/results/measurements.jsonl`, which is not committed.

## T10: one bucket with many small objects

`TestMeasureManyObjects`: one bucket, objects of about 100 bytes under 50 × 200 prefixes, one backup, then 1% of the objects rewritten and a second backup. Peak memory is the highest RSS of the `rclone` and `restic` processes during the run. `BB_IT_RCLONE_DIR_CACHE=1m`.

| Objects | Run | Duration | Listing and manifest | rclone peak | restic peak | Added |
| --- | --- | --- | --- | --- | --- | --- |
| 1M (phase 2) | first | 625 s | | 945 MB | 487 MB | |
| 1M (phase 2) | after 1% changed | 295 s | | | | |
| 5M (BL-441, 2026-12-02) | first | 3,783 s (63 min) | 25 min | 1,284 MB | 1,066 MB | 1.05 GB |
| 5M (BL-441, 2026-12-02) | after 1% changed | 1,793 s (30 min) | 11 min | 1,138 MB | 1,178 MB | 12 MB |

Command:

```bash
BB_IT_NAME=bbm5 PG_IMAGES=17 BB_IT_MEASURE=1 BB_IT_OBJECTS=5000000 BB_IT_RCLONE_DIR_CACHE=1m BB_IT_TIMEOUT=8h scripts/it.sh -run 'TestMeasureManyObjects$'
```

What it shows:

- Time grows a little faster than the object count: 5× the objects take 6× as long, in the first run and in the rerun alike.
- rclone's memory barely grows (945 → 1,284 MB). restic's more than doubles (487 → about 1,100 MB), and is as high in the rerun as in the first run. rclone and restic run side by side, so a runner for buckets of this size needs about 2.5 GB plus headroom: 3 GB.
- The rerun reads only the changed objects (50,000 HEADs; 4,949,975 taken from the previous manifest) and adds 12 MB. It still takes half as long as the first run: listing 5M keys and restic walking the tree cost the same each night.
- **The plan's default deadline of one hour is too short for the first run.** A first attempt in a busy VM took 75 minutes: past the deadline the runner skipped the configuration item and ended the run `partial`, as it should. The measurement now sets `run_seconds` to 12 hours. Whether the app should give large buckets a longer deadline is noted on BL-441.
- 25 of the 5,000,000 objects were not written (the test's own uploads gave up after five tries); the runs backed up the 4,999,975 that were there.
