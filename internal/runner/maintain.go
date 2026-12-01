package runner

import (
	"context"
	"time"

	"github.com/brewless/backup/internal/contract"
)

// Maintain is the maintain command: per destination, prune, then check
// (all data on the plan's full_check_day, a subset otherwise). It never
// runs forget and never runs in the same run as a backup (rule 3).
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
	readAll := r.Now().In(loc).Day() == r.Plan.Limits.FullCheckDay
	ok, failed := 0, 0
	for _, d := range r.Plan.Destinations {
		if r.PastDeadline() {
			fin.Destinations = append(fin.Destinations, contract.DestResult{ID: d.ID, Status: contract.StatusSkipped, Error: &contract.Error{Code: contract.ErrDeadline, Message: "deadline passed"}})
			failed++
			continue
		}
		r.SetItem("maintain " + d.ID)
		res := contract.DestResult{ID: d.ID, Status: contract.StatusFailed}
		repo, err := r.Repo(d, r.Env.RepositoryPassword)
		if err != nil {
			res.Error = cerr(contract.ErrConfig, err)
			fin.Destinations = append(fin.Destinations, res)
			failed++
			continue
		}
		exists, err := r.preflight(ctx, d)
		if err != nil || !exists {
			if err == nil {
				res.Status = contract.StatusSkipped
				res.Error = &contract.Error{Code: contract.ErrDestinationUnreachable, Message: "no repository yet"}
			} else {
				res.Error = cerr(classifyDest(err, contract.ErrDestinationUnreachable), err)
			}
			fin.Destinations = append(fin.Destinations, res)
			failed++
			continue
		}
		before, _ := repo.RawSize(ctx)
		if err := repo.Prune(ctx); err != nil {
			res.Error = cerr(classifyDest(err, contract.ErrInternal), err)
		} else if err := repo.Check(ctx, subset(r.Plan.Limits.CheckSubsetPercent), readAll); err != nil {
			res.Error = cerr(contract.ErrCheckFailed, err)
		} else {
			res.Status = contract.StatusSuccessful
			res.Checked = true
		}
		ds, id, b := r.statsFor(ctx, repo)
		if old := r.status.Destinations[d.ID]; old != nil {
			ds.LastSuccessAt = old.LastSuccessAt
		}
		dests[d.ID] = ds
		res.RepositoryID, res.RepositoryBytes = id, b
		_ = before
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
