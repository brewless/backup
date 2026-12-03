package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/restic"
	"github.com/brewless/backup/internal/scrub"
)

// The runner key's second copy (BL-401, contract "Keys"): Secret Manager is
// regional, so a key kept only in the environment's own region is lost with
// that region, and with it every repository. With runner_key_mirror in the
// plan, backup keeps the same key in a secret of the same name and path in
// the mirror region (the primary repository's), made empty by the control
// plane. It reaches that secret only by the id in the plan, never makes it,
// and never deletes a version.

// mirrorRunnerKey writes the runner key to the mirror when the copy there
// is blank or another key. A failure is logged, not fatal: the backup itself
// is sound, and the next run tries again.
func (r *Runner) mirrorRunnerKey(ctx context.Context) {
	m := r.Plan.RunnerKeyMirror
	if m == nil || m.Region == "" || r.Env.RepositoryPassword == "" {
		return
	}
	if m.Secret == "" {
		r.log().Warn("runner key not mirrored: the plan names no secret id for the copy", "region", m.Region)
		return
	}
	if err := r.writeMirror(ctx, m.Region, m.Secret); err != nil {
		r.log().Warn("runner key not mirrored", "region", m.Region, "error", scrub.Default.String(err.Error()))
	}
}

// writeMirror reaches the copy only by its id (runner_key_mirror.secret);
// like the runner key itself, it never lists or searches secrets.
func (r *Runner) writeMirror(ctx context.Context, region, secretID string) error {
	if region == r.Env.Region {
		return nil
	}
	if data, err := r.API.AccessSecret(ctx, region, secretID, "latest"); err == nil && strings.TrimSpace(string(data)) == r.Env.RepositoryPassword {
		return nil
	}
	if _, err := r.API.CreateSecretVersion(ctx, region, secretID, []byte(r.Env.RepositoryPassword)); err != nil {
		return fmt.Errorf("writing the mirror in %s: %w", region, err)
	}
	r.log().Info("runner key mirrored", "region", region, "secret", r.RunnerKeySecret())
	return nil
}

var errForeignKey = errors.New("the other environment's runner key could not be read")

// repoFor opens the repository a restore or dump reads: the plan's
// destination with this environment's runner key, or, when the request
// names a foreign repository, that destination with the key read from its
// secret (another region's Secret Manager, through the API).
func (r *Runner) repoFor(ctx context.Context, destination string, foreign *contract.ForeignRepository) (contract.Destination, *restic.Repo, error) {
	if foreign == nil {
		d, ok := r.Plan.Destination(destination)
		if !ok {
			return d, nil, fmt.Errorf("destination %s is not in the plan", destination)
		}
		repo, err := r.Repo(d, r.Env.RepositoryPassword)
		return d, repo, err
	}
	d := foreign.Destination
	if d.Kind != "scaleway" || foreign.Key.Region == "" || foreign.Key.Secret == "" {
		return d, nil, errors.New("a foreign repository must be a Scaleway destination with the region and id of its runner key")
	}
	data, err := r.API.AccessSecret(ctx, foreign.Key.Region, foreign.Key.Secret, "latest")
	if err != nil {
		return d, nil, fmt.Errorf("%w: %w", errForeignKey, err)
	}
	key := strings.TrimSpace(string(data))
	if len(key) < 32 {
		return d, nil, fmt.Errorf("%w: the secret holds no key yet", errForeignKey)
	}
	scrub.Default.Add(key)
	repo, err := r.Repo(d, key)
	return d, repo, err
}

func (r *Runner) hasDestination(id string) bool {
	_, ok := r.Plan.Destination(id)
	return ok
}
