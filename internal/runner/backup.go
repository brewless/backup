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
	"github.com/brewless/backup/internal/db"
	"github.com/brewless/backup/internal/ids"
	"github.com/brewless/backup/internal/kit"
	"github.com/brewless/backup/internal/rclone"
	"github.com/brewless/backup/internal/restic"
	"github.com/brewless/backup/internal/s3"
	"github.com/brewless/backup/internal/scrub"
)

// RunnerKeySecret is the Secret Manager name of the runner key.
func (r *Runner) RunnerKeySecret() string {
	return "brewless-backup-" + r.Plan.Application + "-" + r.Plan.EnvironmentSlug
}

// ensureRunnerKey makes the runner key on the very first run and stores
// it in Secret Manager before any repository exists, so a run that dies in
// between leaves a key without a repository, never the reverse.
func (r *Runner) ensureRunnerKey(ctx context.Context) error {
	if r.Env.RepositoryPassword != "" {
		return nil
	}
	secret, err := r.API.FindSecret(ctx, r.Env.Region, r.Env.ProjectID, r.RunnerKeySecret())
	if err != nil {
		return fmt.Errorf("finding secret %s: %w", r.RunnerKeySecret(), err)
	}
	// Another run may have made it already (and died before using it).
	if data, err := r.API.AccessSecret(ctx, r.Env.Region, secret.ID, "latest"); err == nil && len(strings.TrimSpace(string(data))) >= 32 {
		r.Env.RepositoryPassword = strings.TrimSpace(string(data))
		scrub.Default.Add(r.Env.RepositoryPassword)
		r.log().Info("runner key found in Secret Manager")
		return nil
	}
	key := ids.RunnerKey()
	scrub.Default.Add(key)
	if _, err := r.API.CreateSecretVersion(ctx, r.Env.Region, secret.ID, []byte(key)); err != nil {
		return fmt.Errorf("storing the runner key: %w", err)
	}
	r.Env.RepositoryPassword = key
	r.log().Info("runner key made and stored in Secret Manager", "secret", r.RunnerKeySecret())
	return nil
}

// ensureRepo opens a destination's repository, initialising it when it
// does not exist (a secondary from the primary, with its chunker params).
func (r *Runner) ensureRepo(ctx context.Context, d contract.Destination, from *contract.Destination) (*restic.Repo, error) {
	repo, err := r.Repo(d, r.Env.RepositoryPassword)
	if err != nil {
		return nil, err
	}
	ok, err := r.preflight(ctx, d)
	if err != nil {
		return repo, err
	}
	if ok {
		return repo, nil
	}
	if from == nil {
		r.log().Info("initialising repository", "destination", d.ID)
		return repo, repo.Init(ctx)
	}
	src, err := r.RcloneRepo(*from, r.Env.RepositoryPassword)
	if err != nil {
		return repo, err
	}
	r.log().Info("initialising repository from the primary's chunker parameters", "destination", d.ID)
	return repo, repo.InitFrom(ctx, src)
}

// Backup is the backup command.
func (r *Runner) Backup(ctx context.Context) int {
	fin := contract.RunFinished{Command: "backup", StartedAt: r.Started, Items: []contract.ItemResult{}, Destinations: []contract.DestResult{}}
	dests := map[string]*contract.DestStatus{}
	p := r.Plan
	if !p.Enabled {
		r.log().Info("backups are switched off in plan.json; nothing to do")
		for _, it := range p.Items {
			res := newResult(it, r.now())
			res.Status, res.FinishedAt = contract.StatusSkipped, r.now()
			fin.Items = append(fin.Items, res)
		}
		fin.Status = contract.StatusSuccessful
		return r.Finish(ctx, fin, nil, dests)
	}
	primary, _ := p.Primary()
	failRun := func(code string, err error) int {
		fin.Status = contract.StatusFailed
		fin.Error = cerr(code, err)
		r.log().Error("backup failed", "error", fin.Error.Message)
		return r.Finish(ctx, fin, nil, dests)
	}

	if err := r.ensureRunnerKey(ctx); err != nil {
		return failRun(contract.ErrSecretMissing, err)
	}
	repo, err := r.ensureRepo(ctx, primary, nil)
	if err != nil {
		code := classifyDest(err, contract.ErrDestinationUnreachable)
		fin.Destinations = append(fin.Destinations, contract.DestResult{ID: primary.ID, Status: contract.StatusFailed, Error: cerr(code, err)})
		return failRun(code, fmt.Errorf("primary destination: %w", err))
	}
	if r.abandoned {
		for _, d := range p.Destinations {
			if ok, err := r.preflight(ctx, d); err != nil || !ok {
				continue
			}
			if rp, err := r.Repo(d, r.Env.RepositoryPassword); err == nil {
				if err := rp.Unlock(ctx); err != nil {
					r.log().Warn("restic unlock failed", "destination", d.ID, "error", err.Error())
				}
			}
		}
	}

	envRaw, err := r.Store.EnvSnapshotRaw(ctx)
	if err != nil && !s3.IsNotFound(err) {
		r.log().Warn("could not read env-snapshot.json", "error", err.Error())
	}
	var envSnap *contract.EnvSnapshot
	if envRaw != nil {
		if verr := contract.CheckVersion("env-snapshot.json", envRaw); verr != nil {
			envRaw = nil
			r.log().Warn("env-snapshot.json refused", "error", verr.Error())
		} else {
			envSnap = &contract.EnvSnapshot{}
			_ = json.Unmarshal(envRaw, envSnap)
		}
	}

	// Items: databases first, then buckets, then the configuration.
	ordered := append([]contract.Item(nil), p.Items...)
	sort.SliceStable(ordered, func(i, j int) bool { return rank(ordered[i]) < rank(ordered[j]) })
	metas := map[string]kit.DBMeta{}
	var snaps []string
	bytesAdded := int64(0)
	for _, it := range ordered {
		if r.PastDeadline() {
			res := newResult(it, r.now())
			res.Status, res.Error, res.FinishedAt = contract.StatusSkipped, &contract.Error{Code: contract.ErrDeadline, Message: "the run's deadline passed before this item started"}, r.now()
			fin.Items = append(fin.Items, res)
			continue
		}
		r.SetItem(it.Name)
		r.writeStatus(ctx)
		r.log().Info("item started", "item", it.Name, "kind", it.Kind)
		var o itemOutcome
		if it.IsDatabase() {
			o = r.backupDatabase(ctx, repo, primary.ID, it)
		} else {
			o = r.backupBucket(ctx, repo, primary.ID, it)
		}
		if o.meta != nil {
			metas[it.ID] = *o.meta
		}
		snaps = append(snaps, o.snaps...)
		bytesAdded += o.result.BytesAdded
		logItem(r, o.result)
		fin.Items = append(fin.Items, o.result)
	}
	if !r.PastDeadline() {
		r.SetItem("configuration")
		o := r.backupConfig(ctx, repo, primary.ID, envRaw, envSnap)
		snaps = append(snaps, o.snaps...)
		bytesAdded += o.result.BytesAdded
		logItem(r, o.result)
		fin.Items = append(fin.Items, o.result)
	} else {
		fin.Items = append(fin.Items, contract.ItemResult{ID: r.Env.Environment, Kind: contract.KindConfig, Name: "configuration",
			Status: contract.StatusSkipped, SnapshotIDs: map[string]string{}, StartedAt: r.now(), FinishedAt: r.now(),
			Error: &contract.Error{Code: contract.ErrDeadline, Message: "the run's deadline passed before the configuration"}})
	}
	r.SetItem("")

	failed, succeeded := 0, 0
	for _, it := range fin.Items {
		switch it.Status {
		case contract.StatusSuccessful:
			succeeded++
		default:
			failed++
		}
	}
	allOK := failed == 0

	// Check the primary, and that every expected item is in this run.
	pres := contract.DestResult{ID: primary.ID, Status: contract.StatusSuccessful, BytesAdded: bytesAdded}
	if succeeded > 0 {
		r.SetItem("check " + primary.ID)
		full := false
		if err := repo.Check(ctx, subset(p.Limits.CheckSubsetPercent), full); err != nil {
			pres.Status, pres.Error = contract.StatusFailed, cerr(contract.ErrCheckFailed, err)
		} else if missing := r.missingFromRun(ctx, repo, fin.Items); missing != "" {
			pres.Status, pres.Error = contract.StatusFailed, &contract.Error{Code: contract.ErrCheckFailed, Message: "not in this run's snapshots: " + missing}
		} else {
			pres.Checked = true
		}
	}
	// Retention safety rule 1: forget only when every item succeeded and
	// the check passed, and only on this destination.
	if allOK && pres.Checked {
		n, err := r.forget(ctx, repo, p.RetentionFor(primary))
		pres.Forgotten = n
		if err != nil {
			pres.Status, pres.Error = contract.StatusPartial, cerr(classifyDest(err, contract.ErrInternal), fmt.Errorf("forget: %w", err))
		}
	}
	ds, repoID, repoBytes := r.statsFor(ctx, repo)
	pres.RepositoryID, pres.RepositoryBytes = repoID, repoBytes
	if pres.Checked && allOK {
		t := r.now()
		ds.LastSuccessAt = &t
	} else if old := r.status.Destinations[primary.ID]; old != nil {
		ds.LastSuccessAt = old.LastSuccessAt
	}
	dests[primary.ID] = ds
	fin.Destinations = append(fin.Destinations, pres)

	// Secondaries, filled from the primary only when its check passed (rule 5).
	for _, d := range p.Secondaries() {
		if r.PastDeadline() {
			fin.Destinations = append(fin.Destinations, contract.DestResult{ID: d.ID, Status: contract.StatusSkipped, Error: &contract.Error{Code: contract.ErrDeadline, Message: "deadline passed before the copy"}})
			continue
		}
		if !pres.Checked {
			fin.Destinations = append(fin.Destinations, contract.DestResult{ID: d.ID, Status: contract.StatusSkipped, Error: &contract.Error{Code: contract.ErrCheckFailed, Message: "not filled: the primary did not pass its check"}})
			continue
		}
		r.SetItem("copy " + d.ID)
		dres, dstat := r.fillSecondary(ctx, primary, d, allOK)
		if dres.Copied {
			r.mapCopies(ctx, d, fin.Items)
		}
		if dstat != nil {
			if dstat.LastSuccessAt == nil {
				if old := r.status.Destinations[d.ID]; old != nil {
					dstat.LastSuccessAt = old.LastSuccessAt
				}
			}
			dests[d.ID] = dstat
		}
		fin.Destinations = append(fin.Destinations, dres)
	}
	r.SetItem("")

	// Overall status.
	destFailed := false
	for _, d := range fin.Destinations {
		if d.Status != contract.StatusSuccessful {
			destFailed = true
		}
	}
	switch {
	case succeeded == 0, !pres.Checked:
		fin.Status = contract.StatusFailed
	case failed > 0 || destFailed:
		fin.Status = contract.StatusPartial
	default:
		fin.Status = contract.StatusSuccessful
	}
	if fin.Status == contract.StatusFailed && fin.Error == nil {
		fin.Error = firstError(fin)
	}

	// The Recovery Kit on every destination after a run that stored a checked point.
	if pres.Checked {
		r.SetItem("recovery kit")
		if h, err := r.writeKit(ctx, repo, envSnap, metas, dests, fin.Destinations); err != nil {
			r.log().Warn("Recovery Kit not written everywhere", "error", scrub.Default.String(err.Error()))
			if h != "" {
				fin.KitHash = &h
			}
		} else {
			fin.KitHash = &h
		}
	}
	_ = snaps
	return r.Finish(ctx, fin, nil, dests)
}

func rank(it contract.Item) int {
	if it.IsDatabase() {
		return 0
	}
	return 1
}

func subset(pct float64) string {
	if pct <= 0 {
		pct = 1
	}
	s := strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.3f", pct), "0"), ".")
	return s + "%"
}

func logItem(r *Runner, res contract.ItemResult) {
	if res.Status == contract.StatusSuccessful {
		r.log().Info("item finished", "item", res.Name, "status", res.Status, "bytes_read", res.BytesRead, "bytes_added", res.BytesAdded, "files", res.Files)
	} else {
		msg := ""
		if res.Error != nil {
			msg = res.Error.Code + ": " + res.Error.Message
		}
		r.log().Error("item finished", "item", res.Name, "status", res.Status, "error", msg)
	}
}

func firstError(fin contract.RunFinished) *contract.Error {
	for _, d := range fin.Destinations {
		if d.Error != nil {
			return d.Error
		}
	}
	for _, it := range fin.Items {
		if it.Error != nil {
			return it.Error
		}
	}
	return &contract.Error{Code: contract.ErrInternal, Message: "the run failed"}
}

// missingFromRun lists successful items whose snapshots are not in the
// repository under this run's tag.
func (r *Runner) missingFromRun(ctx context.Context, repo *restic.Repo, items []contract.ItemResult) string {
	snaps, err := repo.Snapshots(ctx, "run:"+r.RunID)
	if err != nil {
		return "(could not list: " + err.Error() + ")"
	}
	have := map[string]map[string]bool{}
	for _, s := range snaps {
		id, _ := s.Tag("item")
		part, _ := s.Tag("part")
		if have[id] == nil {
			have[id] = map[string]bool{}
		}
		have[id][part] = true
	}
	var missing []string
	for _, it := range items {
		if it.Status != contract.StatusSuccessful {
			continue
		}
		parts := have[it.ID]
		switch {
		case parts == nil:
			missing = append(missing, it.Name)
		case it.Kind == contract.KindServerlessDatabase || it.Kind == contract.KindDatabase:
			if !parts["data"] || !parts["meta"] {
				missing = append(missing, it.Name)
			}
		}
	}
	return strings.Join(missing, ", ")
}

// forget applies a policy once per item and part (and shard), selected by
// tags with --group-by ” (contract "Inside a repository"). Groups are
// found from the snapshots of this environment; pre-restore snapshots are
// left alone.
func (r *Runner) forget(ctx context.Context, repo *restic.Repo, pol contract.Retention) (int, error) {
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
		if !ok {
			continue
		}
		sel := []string{"env:" + r.Env.Environment, "item:" + item}
		if sh, ok := s.Tag("shard"); ok {
			sel = append(sel, bucket.ShardTag(sh))
		}
		if part, ok := s.Tag("part"); ok {
			sel = append(sel, "part:"+part)
		}
		groups[strings.Join(sel, ",")] = sel
	}
	policy := restic.Policy{Last: pol.Last, Hourly: pol.Hourly, Daily: pol.Daily, Weekly: pol.Weekly, Monthly: pol.Monthly, Yearly: pol.Yearly}
	total := 0
	var errs []error
	for _, k := range sortedKeys(groups) {
		n, err := repo.Forget(ctx, groups[k], policy)
		total += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	return total, errors.Join(errs...)
}

// fillSecondary copies the primary's snapshots of this environment into a
// secondary, checks it and applies its own retention.
func (r *Runner) fillSecondary(ctx context.Context, primary, d contract.Destination, allOK bool) (contract.DestResult, *contract.DestStatus) {
	res := contract.DestResult{ID: d.ID, Status: contract.StatusFailed}
	repo, err := r.ensureRepo(ctx, d, &primary)
	if err != nil {
		res.Error = cerr(classifyDest(err, contract.ErrDestinationUnreachable), err)
		return res, nil
	}
	src, err := r.RcloneRepo(primary, r.Env.RepositoryPassword)
	if err != nil {
		res.Error = cerr(contract.ErrConfig, err)
		return res, nil
	}
	before, _ := repo.RawSize(ctx)
	if err := repo.Copy(ctx, src, []string{"env:" + r.Env.Environment}); err != nil {
		res.Error = cerr(classifyDest(err, contract.ErrCopyFailed), fmt.Errorf("restic copy: %w", err))
		ds, id, b := r.statsFor(ctx, repo)
		res.RepositoryID, res.RepositoryBytes = id, b
		return res, ds
	}
	res.Copied = true
	if err := repo.Check(ctx, subset(r.Plan.Limits.CheckSubsetPercent), false); err != nil {
		res.Error = cerr(contract.ErrCheckFailed, err)
		ds, id, b := r.statsFor(ctx, repo)
		res.RepositoryID, res.RepositoryBytes = id, b
		return res, ds
	}
	res.Checked = true
	res.Status = contract.StatusSuccessful
	if allOK {
		n, err := r.forget(ctx, repo, r.Plan.RetentionFor(d))
		res.Forgotten = n
		if err != nil {
			res.Status, res.Error = contract.StatusPartial, cerr(classifyDest(err, contract.ErrInternal), fmt.Errorf("forget: %w", err))
		}
	}
	ds, id, b := r.statsFor(ctx, repo)
	res.RepositoryID, res.RepositoryBytes = id, b
	if b != nil && *b > before {
		res.BytesAdded = *b - before
	}
	if res.Status == contract.StatusSuccessful && allOK {
		t := r.now()
		ds.LastSuccessAt = &t
	}
	return res, ds
}

// mapCopies fills item snapshot_ids for a secondary: restic copy makes new
// snapshot ids, each pointing at its primary snapshot through "original".
func (r *Runner) mapCopies(ctx context.Context, d contract.Destination, items []contract.ItemResult) {
	repo, err := r.Repo(d, r.Env.RepositoryPassword)
	if err != nil {
		return
	}
	snaps, err := repo.Snapshots(ctx, "run:"+r.RunID)
	if err != nil {
		return
	}
	byOriginal := map[string]string{}
	for _, s := range snaps {
		if s.Original != "" {
			byOriginal[s.Original] = s.ID
		}
	}
	primary, _ := r.Plan.Primary()
	for i := range items {
		if id, ok := byOriginal[items[i].SnapshotIDs[primary.ID]]; ok {
			items[i].SnapshotIDs[d.ID] = id
		}
	}
}

// Tools returns the versions recorded in the kit.
func Tools(ctx context.Context) map[string]string {
	out := map[string]string{"restic": "unknown", "rclone": "unknown", "pg_restore": "unknown"}
	if v, err := restic.Version(ctx); err == nil {
		out["restic"] = v
	}
	if v, err := rclone.Version(ctx); err == nil {
		out["rclone"] = v
	}
	for _, t := range []string{"pg_restore", "pg_dump", "mariadb-dump"} {
		if v, err := db.ToolVersion(ctx, t); err == nil {
			out[t] = v
		}
	}
	return out
}

// writeKit builds the kit from the primary and writes it to every
// destination and the state bucket. It returns the kit hash.
func (r *Runner) writeKit(ctx context.Context, primaryRepo *restic.Repo, envSnap *contract.EnvSnapshot, metas map[string]kit.DBMeta, dests map[string]*contract.DestStatus, results []contract.DestResult) (string, error) {
	// Only destinations this run could reach get the kit; a refused or
	// unreachable one would only add restic's long retries.
	reached := map[string]bool{}
	for _, d := range results {
		if d.Status == contract.StatusSuccessful || d.Status == contract.StatusPartial {
			reached[d.ID] = true
		}
	}
	snaps, err := primaryRepo.Snapshots(ctx, "env:"+r.Env.Environment)
	if err != nil {
		return "", err
	}
	var repos []contract.RecoveryRepo
	for _, d := range r.Plan.Destinations {
		rr := contract.RecoveryRepo{Destination: d.ID, Role: d.Role, Kind: d.Kind, Endpoint: d.Endpoint, Region: d.Region,
			Bucket: d.Bucket, Prefix: d.Prefix, PathStyle: d.PathStyle, Format: 2}
		if d.Lock != nil {
			m := d.Lock.Mode
			rr.Immutable = &m
		}
		if ds := dests[d.ID]; ds != nil && ds.RepositoryID != nil {
			rr.RepositoryID = *ds.RepositoryID
		} else if ds := r.status.Destinations[d.ID]; ds != nil && ds.RepositoryID != nil {
			rr.RepositoryID = *ds.RepositoryID
		}
		repos = append(repos, rr)
	}
	var prev *contract.Recovery
	if b, _, err := r.Store.Get(ctx, "kit/recovery.json"); err == nil {
		prev = &contract.Recovery{}
		if json.Unmarshal(b, prev) != nil {
			prev = nil
		}
	}
	rec := kit.Build(kit.Input{Plan: r.Plan, EnvSnapshot: envSnap, Repositories: repos, Snapshots: snaps, Metas: metas,
		Tools: Tools(ctx), Now: r.Now(), Previous: prev})
	raw, hash := kit.JSON(rec)
	var errs []error
	for i, d := range r.Plan.Destinations {
		if !reached[d.ID] {
			continue
		}
		c, err := r.DestS3(d)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		md, err := kit.Markdown(rec, repos[i])
		if err != nil {
			errs = append(errs, err)
			continue
		}
		root := kit.Root(d.Prefix)
		if _, err := c.Put(ctx, d.Bucket, root+"recovery.json", raw, &s3.PutOptions{ContentType: "application/json"}); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d.ID, err))
			continue
		}
		if _, err := c.Put(ctx, d.Bucket, root+"RECOVERY.md", md, &s3.PutOptions{ContentType: "text/markdown; charset=utf-8"}); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d.ID, err))
		}
	}
	// The state bucket's copy reads as the primary's RECOVERY.md.
	here := repos[0]
	for _, rr := range repos {
		if rr.Role == "primary" {
			here = rr
			break
		}
	}
	if md, err := kit.Markdown(rec, here); err != nil {
		errs = append(errs, err)
	} else if err := r.Store.PutKit(ctx, raw, md); err != nil {
		errs = append(errs, err)
	}
	return hash, errors.Join(errs...)
}

var _ = time.Second
