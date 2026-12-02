package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/ids"
	"github.com/brewless/backup/internal/scrub"
	"github.com/brewless/backup/internal/scw"
)

// rotate is a full rotation (contract "Full key rotation", BL-403): every
// destination is copied into a new repository, with a new master key, under
// the prefix the request names. The old repositories stay; each gets the new
// password as a key file, so a job that still reads the old prefix opens it
// after the secret changed. The secret is written only when every
// destination succeeded, so a run that breaks off leaves the plan and the
// secret as they were.
func (r *Runner) rotate(ctx context.Context, req *contract.Request) contract.RepositoryRotated {
	out := contract.RepositoryRotated{Request: req.ID, Status: contract.StatusFailed, Destinations: []contract.RotatedDestination{}, KeyIDs: map[string]string{}}
	fail := func(code string, err error) contract.RepositoryRotated {
		out.Status, out.Revision = contract.StatusFailed, nil
		out.Error = cerr(code, err)
		r.log().Warn("full rotation failed; the secret and the plan stay as they were", "error", out.Error.Message)
		return out
	}
	if r.Env.RepositoryPassword == "" {
		return fail(contract.ErrSecretMissing, errors.New("there is no runner key yet; the first backup makes it"))
	}
	prefixes := map[string]string{}
	for _, d := range req.Rotate.Destinations {
		prefixes[d.ID] = d.Prefix
	}
	for _, d := range r.Plan.Destinations {
		if prefixes[d.ID] == "" {
			return fail(contract.ErrPlan, fmt.Errorf("the request names no new prefix for destination %s", d.ID))
		}
		if strings.Trim(prefixes[d.ID], "/") == strings.Trim(d.Prefix, "/") {
			return fail(contract.ErrPlan, fmt.Errorf("the new prefix of destination %s is its current one", d.ID))
		}
	}

	secret, err := r.API.FindSecret(ctx, r.Env.Region, r.Env.ProjectID, r.RunnerKeySecret())
	if err != nil {
		return fail(rotateSecretCode(err), fmt.Errorf("finding secret %s: %w", r.RunnerKeySecret(), err))
	}
	// Another rotation since this job mounted the key: going on from the
	// older key would leave the newer one behind.
	latest, err := r.API.AccessSecret(ctx, r.Env.Region, secret.ID, "latest")
	if err != nil {
		return fail(rotateSecretCode(err), fmt.Errorf("reading the runner key: %w", err))
	}
	if strings.TrimSpace(string(latest)) != r.Env.RepositoryPassword {
		return fail(contract.ErrStale, errors.New("the runner key secret has a newer version than this job mounted; nothing was changed"))
	}

	password := ids.RunnerKey()
	scrub.Default.Add(password)
	for _, d := range r.Plan.Destinations {
		res := r.rotateDestination(ctx, d, prefixes[d.ID], password)
		out.Destinations = append(out.Destinations, res.result)
		if res.keyID != "" {
			out.KeyIDs[d.ID] = res.keyID
		}
		if res.result.Status != contract.StatusSuccessful {
			return fail(res.result.Error.Code, fmt.Errorf("destination %s: %s", d.ID, res.result.Error.Message))
		}
	}

	r.SetItem("rotate: secret")
	rev, err := r.API.CreateSecretVersion(ctx, r.Env.Region, secret.ID, []byte(password))
	if err != nil {
		// The answer may be lost after Scaleway stored the version.
		data, rev2, rerr := r.API.AccessSecretRevision(ctx, r.Env.Region, secret.ID, "latest")
		if rerr != nil || strings.TrimSpace(string(data)) != password {
			return fail(rotateSecretCode(err), fmt.Errorf("storing the new runner key: %w", err))
		}
		rev = rev2
	}
	r.Env.RepositoryPassword = password
	out.Status, out.Revision = contract.StatusSuccessful, &rev
	r.log().Info("repositories rotated to a new master key", "destinations", len(out.Destinations), "revision", rev)
	return out
}

type rotatedDestination struct {
	result contract.RotatedDestination
	keyID  string
}

// rotateDestination copies one destination's repository into a new one
// under prefix and gives the old one the new password as a key file.
func (r *Runner) rotateDestination(ctx context.Context, d contract.Destination, prefix, password string) rotatedDestination {
	out := rotatedDestination{result: contract.RotatedDestination{ID: d.ID, OldPrefix: d.Prefix, NewPrefix: prefix, Status: contract.StatusFailed}}
	failed := func(code string, err error) rotatedDestination {
		out.result.Error = cerr(code, err)
		return out
	}
	r.SetItem("rotate " + d.ID)
	r.writeStatus(ctx)

	old, err := r.Repo(d, r.Env.RepositoryPassword)
	if err != nil {
		return failed(contract.ErrConfig, err)
	}
	if ok, err := r.preflight(ctx, d); err != nil || !ok {
		if err == nil {
			err = errors.New("there is no repository at this destination yet")
		}
		return failed(classifyDest(err, contract.ErrDestinationUnreachable), err)
	}
	from, err := r.RcloneRepo(d, r.Env.RepositoryPassword)
	if err != nil {
		return failed(contract.ErrConfig, err)
	}

	nd := d
	nd.Prefix = prefix
	fresh, err := r.Repo(nd, password)
	if err != nil {
		return failed(contract.ErrConfig, err)
	}
	exists, err := fresh.Exists(ctx)
	if err != nil {
		return failed(classifyDest(err, contract.ErrDestinationUnreachable), err)
	}
	// A rotation that broke off left a repository under this prefix with a
	// password that was never stored: it opens nothing, so a new prefix is needed.
	if exists {
		return failed(contract.ErrPlan, fmt.Errorf("a repository already stands under %s", prefix))
	}
	if err := fresh.InitFrom(ctx, from); err != nil {
		return failed(classifyDest(err, contract.ErrDestinationUnreachable), fmt.Errorf("init: %w", err))
	}
	if err := fresh.Copy(ctx, from, []string{"env:" + r.Env.Environment}); err != nil {
		return failed(classifyDest(err, contract.ErrCopyFailed), fmt.Errorf("restic copy: %w", err))
	}
	if err := fresh.Check(ctx, subset(r.Plan.Limits.CheckSubsetPercent), false); err != nil {
		return failed(contract.ErrCheckFailed, err)
	}
	snaps, err := fresh.Snapshots(ctx)
	if err != nil {
		return failed(classifyDest(err, contract.ErrInternal), err)
	}
	kid, err := old.KeyAdd(ctx, password)
	if err != nil {
		return failed(classifyDest(err, contract.ErrInternal), fmt.Errorf("adding the new key to the old repository: %w", err))
	}
	out.keyID = kid
	_, id, size := r.statsFor(ctx, fresh)
	out.result.RepositoryID, out.result.RepositoryBytes = id, size
	out.result.Snapshots = len(snaps)
	out.result.Status = contract.StatusSuccessful
	return out
}

func rotateSecretCode(err error) string {
	if scw.IsDenied(err) {
		return contract.ErrSourceDenied
	}
	return contract.ErrSecretMissing
}
