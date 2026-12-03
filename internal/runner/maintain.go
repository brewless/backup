package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/brewless/backup/internal/bucket"
	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/restic"
	"github.com/brewless/backup/internal/s3"
)

// PruneWeekday is maintain's weekly day in the plan's timezone: prune and a
// check run then. The contract names a weekly day but no plan field for it.
const PruneWeekday = time.Sunday

// maxRunFiles bounds how many runs/ files one maintain reads, newest
// first, to find each item's newest backup run. An item whose newest run
// is not among them is not forgotten.
const maxRunFiles = 1000

// Maintain is the maintain command, run daily as the prune identity
// (contract "Retention and maintenance"). Per destination: forget per item
// where that item's newest backup run succeeded there and passed check
// (rule 1); on the weekly day prune, unless forget failed there (rule 3);
// then check, on the weekly day a subset and on the plan's full_check_day
// all data. It never runs in the same run as a backup.
func (r *Runner) Maintain(ctx context.Context) int {
	fin := contract.RunFinished{Command: "maintain", StartedAt: r.Started}
	dests := map[string]*contract.DestStatus{}
	if r.Env.RepositoryPassword == "" {
		fin.Status = contract.StatusFailed
		fin.Error = &contract.Error{Code: contract.ErrSecretMissing, Message: "no runner key: the first backup has not run yet"}
		return r.Finish(ctx, fin, nil, dests)
	}
	loc, err := time.LoadLocation(r.Plan.Timezone)
	if err != nil {
		loc = time.UTC
	}
	today := r.Now().In(loc)
	readAll := today.Day() == r.Plan.Limits.FullCheckDay
	pruneDay := today.Weekday() == r.Env.PruneWeekday
	clean, err := r.cleanItems(ctx)
	if err != nil {
		// Without runs/ nothing may be forgotten; prune and check still run.
		r.log().Warn("could not read runs/; nothing is forgotten in this run", "error", err.Error())
		clean = map[string]map[string]bool{}
	}
	ok, failed := 0, 0
	for _, d := range r.Plan.Destinations {
		if r.PastDeadline() {
			fin.Destinations = append(fin.Destinations, contract.DestResult{ID: d.ID, Status: contract.StatusSkipped, Error: &contract.Error{Code: contract.ErrDeadline, Message: "deadline passed"}})
			failed++
			continue
		}
		r.SetItem("maintain " + d.ID)
		res, ds := r.maintainDestination(ctx, d, clean[d.ID], pruneDay, readAll)
		if ds != nil {
			if old := r.status.Destinations[d.ID]; old != nil {
				ds.LastSuccessAt = old.LastSuccessAt
			}
			dests[d.ID] = ds
		}
		if res.Status == contract.StatusSuccessful {
			ok++
		} else {
			failed++
		}
		fin.Destinations = append(fin.Destinations, res)
	}
	r.SetItem("")
	switch {
	case failed == 0:
		fin.Status = contract.StatusSuccessful
	case ok == 0:
		fin.Status = contract.StatusFailed
		fin.Error = firstError(fin)
	default:
		fin.Status = contract.StatusPartial
	}
	return r.Finish(ctx, fin, nil, dests)
}

func (r *Runner) maintainDestination(ctx context.Context, d contract.Destination, clean map[string]bool, pruneDay, readAll bool) (contract.DestResult, *contract.DestStatus) {
	res := contract.DestResult{ID: d.ID, Status: contract.StatusFailed}
	repo, err := r.Repo(d, r.Env.RepositoryPassword)
	if err != nil {
		res.Error = cerr(contract.ErrConfig, err)
		return res, nil
	}
	exists, err := r.preflight(ctx, d)
	if err != nil || !exists {
		if err == nil {
			res.Status = contract.StatusSkipped
			res.Error = &contract.Error{Code: contract.ErrDestinationUnreachable, Message: "no repository yet"}
		} else {
			res.Error = cerr(classifyDest(err, contract.ErrDestinationUnreachable), err)
		}
		return res, nil
	}
	n, err := r.forget(ctx, repo, r.Plan.RetentionFor(d), func(item string) bool { return clean[item] })
	res.Forgotten = n
	if err != nil {
		res.Error = cerr(classifyDest(err, contract.ErrInternal), fmt.Errorf("forget: %w", err))
	} else if pruneDay {
		if err := repo.Prune(ctx); err != nil {
			res.Error = cerr(classifyDest(err, contract.ErrInternal), fmt.Errorf("prune: %w", err))
		}
	}
	if res.Error == nil && (pruneDay || readAll) {
		if err := repo.Check(ctx, subset(r.Plan.Limits.CheckSubsetPercent), readAll); err != nil {
			res.Error = cerr(contract.ErrCheckFailed, err)
		} else {
			res.Checked = true
		}
	}
	if res.Error == nil {
		res.Status = contract.StatusSuccessful
	}
	ds, id, b := r.statsFor(ctx, repo)
	res.RepositoryID, res.RepositoryBytes = id, b
	return res, ds
}

// cleanItems reads runs/ newest first and returns, per destination, the
// items whose newest backup run succeeded there: the item succeeded, has a
// snapshot on that destination, and the destination passed its check in
// that run (retention safety rule 1).
func (r *Runner) cleanItems(ctx context.Context) (map[string]map[string]bool, error) {
	var files []s3.ListItem
	err := r.Store.S3.List(ctx, r.Store.Bucket, r.Store.Prefix+"runs/", func(it s3.ListItem) error {
		if strings.HasSuffix(it.Key, ".json") {
			files = append(files, it)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// A run's file is written once, when it ends; backups never overlap.
	sort.SliceStable(files, func(i, j int) bool { return files[i].LastModified.After(files[j].LastModified) })
	if len(files) > maxRunFiles {
		files = files[:maxRunFiles]
	}
	var runs []contract.RunFinished
	for _, f := range files {
		b, _, err := r.Store.S3.GetBytes(ctx, r.Store.Bucket, f.Key)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f.Key, err)
		}
		var rep struct {
			Event string               `json:"event"`
			Data  contract.RunFinished `json:"data"`
		}
		if json.Unmarshal(b, &rep) != nil || rep.Event != contract.EventRunFinished || rep.Data.Command != "backup" {
			continue
		}
		runs = append(runs, rep.Data)
	}
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].StartedAt.After(runs[j].StartedAt) })
	out := map[string]map[string]bool{}
	for _, d := range r.Plan.Destinations {
		out[d.ID] = map[string]bool{}
	}
	seen := map[string]bool{}
	for _, fin := range runs {
		checked := map[string]bool{}
		for _, dr := range fin.Destinations {
			checked[dr.ID] = dr.Checked
		}
		for _, it := range fin.Items {
			for _, d := range r.Plan.Destinations {
				key := itemKey(it.ID, it.Kind)
				k := d.ID + "/" + key
				if seen[k] {
					continue
				}
				seen[k] = true
				out[d.ID][key] = it.Status == contract.StatusSuccessful && it.SnapshotIDs[d.ID] != "" && checked[d.ID]
			}
		}
	}
	return out, nil
}

// forget applies a policy once per item and part (and shard), selected by
// tags with --group-by ” (contract "Inside a repository"), to the items
// allow accepts. Groups are found from the snapshots of this environment;
// pre-restore snapshots are left alone.
func (r *Runner) forget(ctx context.Context, repo *restic.Repo, pol contract.Retention, allow func(item string) bool) (int, error) {
	snaps, err := repo.Snapshots(ctx, "env:"+r.Env.Environment)
	if err != nil {
		return 0, err
	}
	groups := map[string][]string{}
	for _, s := range snaps {
		if s.HasTag("pre-restore") {
			continue
		}
		item, ok := s.Tag("item")
		kind, _ := s.Tag("kind")
		if !ok || !allow(itemKey(item, kind)) {
			continue
		}
		sel := []string{"env:" + r.Env.Environment, "item:" + item}
		// The configuration and the build context share the environment's
		// ULID as item, and restic cannot leave a tag out of a selection:
		// the kind keeps the configuration's group from taking in the
		// build context's snapshots (BL-401). Every other item has one kind.
		if kind != "" {
			sel = append(sel, "kind:"+kind)
		}
		if sh, ok := s.Tag("shard"); ok {
			sel = append(sel, bucket.ShardTag(sh))
		}
		if part, ok := s.Tag("part"); ok {
			sel = append(sel, "part:"+part)
		}
		// One database of an item with databases "all" keeps its own history (BL-398).
		if name, ok := s.Tag("db"); ok {
			sel = append(sel, "db:"+name)
		}
		groups[strings.Join(sel, ",")] = sel
	}
	policy := restic.Policy{Last: pol.Last, Hourly: pol.Hourly, Daily: pol.Daily, Weekly: pol.Weekly, Monthly: pol.Monthly, Yearly: pol.Yearly}
	total := 0
	var errs []error
	for _, k := range sortedKeys(groups) {
		n, err := repo.Forget(ctx, groups[k], r.feedPolicy(groups[k], policy))
		total += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	return total, errors.Join(errs...)
}

// pin adds or removes the pinned tag on a recovery point's snapshots on
// every destination (maintain --request, kinds pin and unpin). A tag change
// replaces snapshot files, so only maintain does it. A destination that
// does not hold the point (not copied there, or forgotten) has nothing to
// change and is successful; the control plane marks the point only when
// every destination is.
func (r *Runner) pin(ctx context.Context, req *contract.Request, on bool) (string, *contract.Error, contract.PointTagged) {
	point := req.Pin.Point
	out := contract.PointTagged{Request: req.ID, Point: point, Pinned: on, Destinations: []contract.PointTagDest{}}
	sel := []string{"env:" + r.Env.Environment, point}
	var add, remove []string
	if on {
		add = []string{"pinned"}
	} else {
		remove = []string{"pinned"}
	}
	var firstErr *contract.Error
	ok, failed := 0, 0
	for _, d := range r.Plan.Destinations {
		r.SetItem("pin " + d.ID)
		res := r.pinOn(ctx, d, sel, add, remove)
		if res.Error != nil {
			res.Status = contract.StatusFailed
			if firstErr == nil {
				firstErr = res.Error
			}
			failed++
		} else {
			res.Status = contract.StatusSuccessful
			ok++
		}
		out.Destinations = append(out.Destinations, res)
	}
	r.SetItem("")
	switch {
	case failed == 0:
		return contract.StatusSuccessful, nil, out
	case ok > 0:
		return contract.StatusPartial, firstErr, out
	default:
		return contract.StatusFailed, firstErr, out
	}
}

func (r *Runner) pinOn(ctx context.Context, d contract.Destination, sel, add, remove []string) contract.PointTagDest {
	res := contract.PointTagDest{ID: d.ID}
	repo, err := r.Repo(d, r.Env.RepositoryPassword)
	if err != nil {
		res.Error = cerr(contract.ErrConfig, err)
		return res
	}
	if ok, err := r.preflight(ctx, d); err != nil || !ok {
		if err == nil {
			err = fmt.Errorf("destination %s has no repository yet", d.ID)
		}
		res.Error = cerr(classifyDest(err, contract.ErrDestinationUnreachable), err)
		return res
	}
	snaps, err := repo.Snapshots(ctx, sel...)
	if err != nil {
		res.Error = cerr(classifyDest(err, contract.ErrInternal), err)
	} else if len(snaps) > 0 {
		if err := repo.ChangeTags(ctx, sel, add, remove); err != nil {
			res.Error = cerr(classifyDest(err, contract.ErrInternal), err)
		}
	}
	if cfg, err := repo.RepoConfig(ctx); err == nil {
		id := cfg.ID
		res.RepositoryID = &id
	}
	if n, err := repo.RawSize(ctx); err == nil {
		res.RepositoryBytes = &n
	}
	return res
}
