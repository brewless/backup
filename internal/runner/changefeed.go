package runner

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/brewless/backup/internal/bucket"
	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/restic"
	"github.com/brewless/backup/internal/scw"
)

// The change feed (contract "Change feed", BL-403): for a very large bucket the
// Object Storage request log in Cockpit says which objects were written or
// removed since its newest snapshot. A bucket nothing changed in is not read
// again: its newest snapshot stands for this recovery point too (carried). In
// a sharded bucket only the shards something changed in are read; the root
// shard, which holds the manifest, always is. On the plan's full weekday,
// and whenever the log cannot say for sure, the bucket is read in full.

const (
	// feedOverlap is how far before the newest snapshot the log is read: a
	// log line can reach Loki some time after its request.
	feedOverlap = 10 * time.Minute
	// feedLag leaves the newest seconds out; their lines may still be on their way.
	feedLag = 30 * time.Second
	// feedWindow is how far back Cockpit keeps the log (7 days), less a margin.
	feedWindow = 6*24*time.Hour + 12*time.Hour
	feedLimit  = 5000
	feedPages  = 200
	// carryTag marks a shard a run did not read again, on that run's root shard snapshot.
	carryTag = "carry:"
)

// feedDecision says how one bucket is taken this run.
type feedDecision struct {
	result  *contract.FeedResult
	changed map[string]bool // shards something changed in; nil for "read everything"
	since   *restic.Snapshot
}

func fullRead(reason string) feedDecision {
	return feedDecision{result: &contract.FeedResult{Mode: "full", Reason: reason}}
}

// full reports whether every shard is read.
func (f feedDecision) full() bool { return f.changed == nil }

// read reports whether a shard is read this run.
func (f feedDecision) read(shard string) bool {
	return f.full() || shard == bucket.RootShard || f.changed[shard]
}

// feedFor decides for a bucket item of the plan's change_feed; for any other
// bucket it returns a decision without a result, which reads everything.
func (r *Runner) feedFor(ctx context.Context, repo *restic.Repo, it contract.Item) feedDecision {
	if r.Plan == nil || !r.Plan.ChangeFeed.Has(it.ID) {
		return feedDecision{}
	}
	if int(r.Now().In(r.planLocation()).Weekday()) == r.Plan.ChangeFeed.FullWeekday {
		return fullRead("reconcile")
	}
	tags := []string{"item:" + it.ID, "kind:bucket"}
	if it.Shard == "prefix" {
		tags = append(tags, bucket.ShardTag(bucket.RootShard))
	}
	snaps, err := repo.Snapshots(ctx, tags...)
	if err != nil || len(snaps) == 0 {
		return fullRead("first")
	}
	newest := snaps[len(snaps)-1]
	if r.Now().Sub(newest.Time) > feedWindow {
		return fullRead("log_window")
	}
	changed, n, err := r.changedShards(ctx, it, newest.Time)
	if err != nil {
		r.log().Warn("change feed not read; reading the bucket in full", "item", it.Name, "error", err.Error())
		return fullRead("log_unreadable")
	}
	if changed == nil {
		return fullRead("unknown_key")
	}
	return feedDecision{result: &contract.FeedResult{Mode: "feed", Changes: n}, changed: changed, since: &newest}
}

// changedShards reads the log of the bucket since a moment. A nil map with a
// nil error means a line named no key, so the shard is unknown.
func (r *Runner) changedShards(ctx context.Context, it contract.Item, since time.Time) (map[string]bool, int, error) {
	region := it.Region
	if region == "" {
		region = r.Env.Region
	}
	lokiURL, err := r.API.LogsURL(ctx, region, r.Env.ProjectID)
	if err != nil {
		return nil, 0, err
	}
	start := since.Add(-feedOverlap).UnixNano()
	end := r.Now().Add(-feedLag).UnixNano()
	changed := map[string]bool{}
	n := 0
	for page := 0; page < feedPages && start < end; page++ {
		entries, err := r.API.QueryRange(ctx, lokiURL, scw.ChangeQuery(it.Name), start, end, feedLimit)
		if err != nil {
			return nil, 0, err
		}
		for _, e := range entries {
			key, ok := scw.ChangedKey(e.Line)
			if !ok {
				return nil, 0, nil
			}
			changed[shardOf(key)] = true
			n++
		}
		if len(entries) < feedLimit {
			return changed, n, nil
		}
		start = entries[len(entries)-1].TS + 1
	}
	if start < end {
		return nil, 0, fmt.Errorf("more than %d changes; reading in full", feedPages*feedLimit)
	}
	return changed, n, nil
}

// shardOf is the top-level prefix of a key, as bucket.Shards names it.
func shardOf(key string) string {
	if i := strings.IndexByte(key, '/'); i >= 0 {
		return key[:i+1]
	}
	return bucket.RootShard
}

// carried is the result of a bucket nothing changed in: its newest snapshot
// stands for this point, and no snapshot is made.
func (r *Runner) carried(it contract.Item, primary string, f feedDecision) itemOutcome {
	out := itemOutcome{result: newResult(it, r.now())}
	res := &out.result
	f.result.Carried = true
	res.ChangeFeed = f.result
	res.SnapshotIDs[primary] = f.since.ID
	res.Status = contract.StatusSuccessful
	res.FinishedAt = r.now()
	r.log().Info("nothing changed in the bucket since its newest snapshot; carried", "item", it.Name)
	return out
}

func carryTagOf(shard string) string {
	return carryTag + strings.TrimPrefix(bucket.ShardTag(shard), "shard:")
}

func (r *Runner) planLocation() *time.Location {
	if r.Plan != nil {
		if l, err := time.LoadLocation(r.Plan.Timezone); err == nil {
			return l
		}
	}
	return time.UTC
}

// isCarried reports a result the change feed carried: it has no snapshot of its own in this run.
func isCarried(res contract.ItemResult) bool {
	return res.ChangeFeed != nil && res.ChangeFeed.Carried
}

// completePoint adds to the snapshots of a recovery point what the change
// feed carried: a bucket without a snapshot of its own in that run, and the
// shards its root snapshot names as carried, each as its newest snapshot
// not later than the point.
func (r *Runner) completePoint(ctx context.Context, repo *restic.Repo, point, item string, inRun []restic.Snapshot) ([]restic.Snapshot, error) {
	run := strings.TrimPrefix(point, "run:")
	var at time.Time
	var carriedShards []string
	if len(inRun) > 0 {
		at = inRun[0].Time
		for _, s := range inRun {
			for _, t := range s.Tags {
				if strings.HasPrefix(t, carryTag) {
					carriedShards = append(carriedShards, "shard:"+strings.TrimPrefix(t, carryTag))
				}
			}
		}
		if len(carriedShards) == 0 {
			return inRun, nil
		}
	} else {
		others, err := repo.Snapshots(ctx, "run:"+run)
		if err != nil {
			return nil, err
		}
		if len(others) == 0 {
			return nil, fmt.Errorf("no recovery point %s", point)
		}
		at = others[0].Time
	}
	all, err := repo.Snapshots(ctx, "item:"+item, "kind:bucket")
	if err != nil {
		return nil, err
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Time.Before(all[j].Time) })
	newest := func(tag string) *restic.Snapshot {
		var found *restic.Snapshot
		for i := range all {
			if all[i].Time.After(at) {
				break
			}
			if tag == "" || all[i].HasTag(tag) {
				found = &all[i]
			}
		}
		return found
	}
	if len(inRun) == 0 {
		s := newest("")
		if s == nil {
			return nil, fmt.Errorf("no snapshots of item %s in recovery point %s", item, point)
		}
		return []restic.Snapshot{*s}, nil
	}
	out := append([]restic.Snapshot(nil), inRun...)
	for _, tag := range carriedShards {
		if s := newest(tag); s != nil {
			out = append(out, *s)
		}
	}
	return out, nil
}

// feedPolicy keeps, for an item of the change feed, every snapshot within the
// daily retention plus a week: a recovery point near the end of retention may
// stand on a carried snapshot up to a week older than itself (the full
// weekday reads everything once a week).
func (r *Runner) feedPolicy(sel []string, p restic.Policy) restic.Policy {
	if r.Plan == nil || r.Plan.ChangeFeed == nil {
		return p
	}
	for _, t := range sel {
		if id, ok := strings.CutPrefix(t, "item:"); ok && r.Plan.ChangeFeed.Has(id) {
			days := p.Daily
			if days < 1 {
				days = 1
			}
			p.Within = fmt.Sprintf("%dd", days+7)
		}
	}
	return p
}
