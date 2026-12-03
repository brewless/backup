package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/db"
	"github.com/brewless/backup/internal/ids"
	"github.com/brewless/backup/internal/kit"
	"github.com/brewless/backup/internal/rclone"
	"github.com/brewless/backup/internal/restic"
	"github.com/brewless/backup/internal/s3"
	"github.com/brewless/backup/internal/scrub"
)

// RunnerKeySecret is the Secret Manager name of the runner key, for logs.
// The runner reaches the secret only by its id (runnerKeySecretID).
func (r *Runner) RunnerKeySecret() string {
	return "brewless-backup-" + r.Plan.Application + "-" + r.Plan.EnvironmentSlug
}

// MinRunnerKeyLength is the shortest runner key the runner accepts; a
// shorter one is the blank first version.
const MinRunnerKeyLength = 32

// runnerKeySecretID is the id the runner reads and writes its key by.
// Without it the runner does not search: listing secrets is refused under
// its Secret Manager condition, and it may reach no other secret.
func (r *Runner) runnerKeySecretID() (string, error) {
	if r.Env.RunnerKeySecretID == "" {
		return "", fmt.Errorf("BB_RUNNER_KEY_SECRET_ID is not set: the runner reaches the runner key secret %s only by its id", r.RunnerKeySecret())
	}
	return r.Env.RunnerKeySecretID, nil
}

// ensureRunnerKey makes the runner key on the very first run and stores
// it in Secret Manager before any repository exists, so a run that dies in
// between leaves a key without a repository, never the reverse.
func (r *Runner) ensureRunnerKey(ctx context.Context) error {
	if r.Env.RepositoryPassword != "" {
		return nil
	}
	secretID, err := r.runnerKeySecretID()
	if err != nil {
		return err
	}
	// Another run may have made it already (and died before using it).
	if data, err := r.API.AccessSecret(ctx, r.Env.Region, secretID, "latest"); err == nil && len(strings.TrimSpace(string(data))) >= MinRunnerKeyLength {
		r.Env.RepositoryPassword = strings.TrimSpace(string(data))
		scrub.Default.Add(r.Env.RepositoryPassword)
		r.log().Info("runner key found in Secret Manager")
		return nil
	}
	key := ids.RunnerKey()
	scrub.Default.Add(key)
	if _, err := r.API.CreateSecretVersion(ctx, r.Env.Region, secretID, []byte(key)); err != nil {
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
	// The temporary Instance (--source mount) backs up only the mount
	// buckets, into the primary only: it holds no secondary's credentials
	// (T-K6), and the job keeps the key's second copy.
	mountRun := r.Source == contract.SourceMount
	if !mountRun {
		r.mirrorRunnerKey(ctx)
	}
	repo, err := r.ensureRepo(ctx, primary, nil)
	if err != nil {
		code := classifyDest(err, contract.ErrDestinationUnreachable)
		fin.Destinations = append(fin.Destinations, contract.DestResult{ID: primary.ID, Status: contract.StatusFailed, Error: cerr(code, err)})
		return failRun(code, fmt.Errorf("primary destination: %w", err))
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

	// Items: databases first, then buckets, then the configuration. The
	// temporary Instance (--source mount) takes only the mount buckets.
	ordered := append([]contract.Item(nil), p.Items...)
	sort.SliceStable(ordered, func(i, j int) bool { return rank(ordered[i]) < rank(ordered[j]) })
	if mountRun {
		ordered = mountItems(ordered)
		if len(ordered) == 0 {
			r.log().Info("the plan has no bucket with source mount; nothing to do")
			fin.Status = contract.StatusSuccessful
			return r.Finish(ctx, fin, nil, dests)
		}
	}
	metas := map[string]kit.DBMeta{}
	var snaps []string
	bytesAdded, buildBytes := int64(0), int64(0)
	for _, it := range ordered {
		if r.PastDeadline() {
			res := newResult(it, r.now())
			res.Status, res.Error, res.FinishedAt = contract.StatusSkipped, &contract.Error{Code: contract.ErrDeadline, Message: "the run's deadline passed before this item started"}, r.now()
			fin.Items = append(fin.Items, res)
			continue
		}
		// The job never mounts: a bucket with source mount is the Instance's.
		if !mountRun && isMountItem(it) {
			res := newResult(it, r.now())
			res.Status, res.FinishedAt = contract.StatusSkipped, r.now()
			fin.Items = append(fin.Items, res)
			continue
		}
		// Application-consistent mode (consistent.go): down before the first database, up when its scope ends.
		it = r.consistentStep(ctx, it, &fin)
		r.SetItem(it.Name)
		r.writeStatus(ctx)
		r.log().Info("item started", "item", it.Name, "kind", it.Kind)
		var o itemOutcome
		if it.IsDatabase() {
			o = r.backupDatabase(ctx, repo, primary.ID, it)
			r.consistentResult(&o.result)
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
	r.consistentStep(ctx, contract.Item{}, &fin)
	if mountRun {
		// No configuration and no build context: the job's run has them.
	} else if !r.PastDeadline() {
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
	// The build context after the configuration (BL-401).
	if p.BuildContext != nil && !mountRun {
		if r.PastDeadline() {
			fin.Items = append(fin.Items, r.buildSkipped())
		} else {
			r.SetItem("build")
			r.writeStatus(ctx)
			o := r.backupBuild(ctx, repo, primary.ID, p.BuildContext)
			if o.result.Status == contract.StatusSuccessful {
				buildBytes = o.result.BytesRead
			}
			snaps = append(snaps, o.snaps...)
			bytesAdded += o.result.BytesAdded
			logItem(r, o.result)
			fin.Items = append(fin.Items, o.result)
		}
	}
	r.SetItem("")

	failed, succeeded := 0, 0
	for _, it := range fin.Items {
		switch {
		case it.Status == contract.StatusSuccessful:
			succeeded++
		case isOnInstance(it):
			// Neither: the Instance's run.finished completes the point.
			continue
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
	// A backup never forgets (retention safety rule 1): the runner may not
	// delete outside locks/; maintain forgets as the prune identity.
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
		if mountRun {
			// The next job run's restic copy takes these snapshots there.
			fin.Destinations = append(fin.Destinations, contract.DestResult{ID: d.ID, Status: contract.StatusSkipped})
			continue
		}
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
		// The Instance leaves the secondaries to the next job run.
		leftToJob := mountRun && d.Status == contract.StatusSkipped && d.Error == nil
		if d.Status != contract.StatusSuccessful && !leftToJob {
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
		if h, err := r.writeKit(ctx, repo, envSnap, metas, buildBytes, dests, fin.Destinations); err != nil {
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

func isMountItem(it contract.Item) bool {
	return it.Kind == contract.KindBucket && it.Source == contract.SourceMount
}

func mountItems(items []contract.Item) []contract.Item {
	var out []contract.Item
	for _, it := range items {
		if isMountItem(it) {
			out = append(out, it)
		}
	}
	return out
}

// isOnInstance is a job's bucket with source mount: skipped without an
// error, which the temporary Instance backs up for the same point.
func isOnInstance(it contract.ItemResult) bool {
	return it.Status == contract.StatusSkipped && it.Error == nil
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
	snaps, err := repo.Snapshots(ctx, "run:"+r.pointRun())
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
		if it.Status != contract.StatusSuccessful || isCarried(it) {
			continue
		}
		parts := have[it.ID]
		switch {
		case parts == nil:
			missing = append(missing, it.Name)
		// The configuration and the build context share the environment's
		// ULID as item; the part tells them apart (BL-401).
		case it.Kind == contract.KindConfig:
			if !parts[""] {
				missing = append(missing, it.Name)
			}
		case it.Kind == contract.KindBuild:
			if !parts["build"] {
				missing = append(missing, it.Name)
			}
		case it.Kind == contract.KindServerlessDatabase || it.Kind == contract.KindDatabase:
			if !parts["data"] || !parts["meta"] {
				missing = append(missing, it.Name)
			}
		}
	}
	return strings.Join(missing, ", ")
}

// fillSecondary copies the primary's snapshots of this environment into a
// secondary and checks it. Its own retention is applied by maintain.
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
	snaps, err := repo.Snapshots(ctx, "run:"+r.pointRun())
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
func (r *Runner) writeKit(ctx context.Context, primaryRepo *restic.Repo, envSnap *contract.EnvSnapshot, metas map[string]kit.DBMeta, buildBytes int64, dests map[string]*contract.DestStatus, results []contract.DestResult) (string, error) {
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
		Tools: Tools(ctx), Now: r.Now(), Previous: prev, BuildBytes: buildBytes})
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
