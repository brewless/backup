package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/rclone"
	"github.com/brewless/backup/internal/restic"
	"github.com/brewless/backup/internal/s3"
	"github.com/brewless/backup/internal/scrub"
)

// destCreds returns the key for a destination: BB_DEST_<ULID>_* when
// given, else the runner's own key for a Scaleway destination (the
// primary lives in the environment's own project).
func (r *Runner) destCreds(d contract.Destination) (Creds, error) {
	if c, ok := r.Env.Dest(d.ID); ok {
		return c, nil
	}
	if d.Kind == "scaleway" {
		return Creds{r.Env.AccessKey, r.Env.SecretKey}, nil
	}
	return Creds{}, fmt.Errorf("no credentials for destination %s (BB_DEST_%s_ACCESS_KEY/_SECRET_KEY)", d.ID, strings.ToUpper(d.ID))
}

func repoURL(d contract.Destination) string {
	return "s3:" + strings.TrimRight(d.Endpoint, "/") + "/" + d.Bucket + "/" + strings.Trim(d.Prefix, "/")
}

func (r *Runner) cacheDir(d contract.Destination) string {
	dir := filepath.Join(r.Env.WorkDir, "cache", d.ID)
	_ = os.MkdirAll(dir, 0o700)
	return dir
}

// Repo opens a destination through restic's own S3 backend.
func (r *Runner) Repo(d contract.Destination, password string) (*restic.Repo, error) {
	c, err := r.destCreds(d)
	if err != nil {
		return nil, err
	}
	scrub.Default.Add(c.SecretKey, password)
	lookup := "dns"
	if d.PathStyle {
		lookup = "path"
	}
	return &restic.Repo{
		URL:      repoURL(d),
		Env:      []string{"AWS_ACCESS_KEY_ID=" + c.AccessKey, "AWS_SECRET_ACCESS_KEY=" + c.SecretKey, "AWS_DEFAULT_REGION=" + d.Region},
		Options:  []string{"s3.bucket-lookup=" + lookup, "s3.region=" + d.Region},
		Password: password,
		CacheDir: r.cacheDir(d),
	}, nil
}

// RcloneRepo opens a destination through rclone, for use as the source of
// restic copy and init --copy-chunker-params: restic reads AWS_* for one
// repository only, so the other side's key must come through rclone.
func (r *Runner) RcloneRepo(d contract.Destination, password string) (*restic.Repo, error) {
	c, err := r.destCreds(d)
	if err != nil {
		return nil, err
	}
	rem := rclone.Remote{Name: "bbfrom", Endpoint: d.Endpoint, Region: d.Region, AccessKey: c.AccessKey, SecretKey: c.SecretKey, PathStyle: d.PathStyle, Provider: provider(d.Kind)}
	return &restic.Repo{
		URL:      "rclone:" + rem.Path(d.Bucket, d.Prefix),
		Env:      rem.Env(),
		Password: password,
	}, nil
}

func provider(kind string) string {
	switch kind {
	case "scaleway":
		return "Scaleway"
	default:
		return "Other"
	}
}

// DestS3 is a plain S3 client for a destination (kit files, capability test).
func (r *Runner) DestS3(d contract.Destination) (*s3.Client, error) {
	c, err := r.destCreds(d)
	if err != nil {
		return nil, err
	}
	return s3.New(d.Endpoint, d.Region, c.AccessKey, c.SecretKey, d.PathStyle), nil
}

// SourceS3 is a client for a source bucket in a Scaleway region, with the
// runner's key (or, for run restore, the restore application's key).
func (r *Runner) SourceS3(region string) *s3.Client {
	return s3.New(r.Env.S3EndpointFor(region), region, r.Env.AccessKey, r.Env.SecretKey, r.Env.S3Endpoint != "")
}

// SourceRemote is the rclone remote for source buckets in a region.
func (r *Runner) SourceRemote(region string) rclone.Remote {
	p := "Scaleway"
	if r.Env.S3Endpoint != "" {
		p = "Minio"
	}
	return rclone.Remote{Name: "bbsrc", Endpoint: r.Env.S3EndpointFor(region), Region: region,
		AccessKey: r.Env.AccessKey, SecretKey: r.Env.SecretKey, PathStyle: r.Env.S3Endpoint != "", Provider: p}
}

// preflight checks a destination with one HEAD on the repository's config
// before restic touches it: restic retries refused or unreachable requests
// for up to 15 minutes, which would hide a revoked key (T16) behind a long
// wait. It reports whether the repository exists.
func (r *Runner) preflight(ctx context.Context, d contract.Destination) (bool, error) {
	c, err := r.DestS3(d)
	if err != nil {
		return false, err
	}
	key := strings.Trim(d.Prefix, "/")
	if key != "" {
		key += "/"
	}
	pctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	_, err = c.Head(pctx, d.Bucket, key+"config")
	switch {
	case err == nil:
		return true, nil
	case s3.IsNotFound(err):
		return false, nil
	case s3.IsDenied(err):
		return false, fmt.Errorf("destination %s refused the key: %w", d.ID, err)
	default:
		return false, fmt.Errorf("destination %s: %w", d.ID, err)
	}
}

// classify maps an error from a destination to a contract error code.
func classifyDest(err error, fallback string) string {
	if err == nil {
		return ""
	}
	var re *restic.Error
	if errors.As(err, &re) && re.ExitCode == restic.ExitLockFailed {
		return contract.ErrLockFailed
	}
	if s3.IsDenied(err) {
		return contract.ErrDestinationDenied
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "unable to create lock") || strings.Contains(msg, "repository is already locked"):
		return contract.ErrLockFailed
	case strings.Contains(msg, "accessdenied") || strings.Contains(msg, "access denied") || strings.Contains(msg, "403") ||
		strings.Contains(msg, "invalidaccesskeyid") || strings.Contains(msg, "signaturedoesnotmatch") || strings.Contains(msg, "wrong password"):
		return contract.ErrDestinationDenied
	case strings.Contains(msg, "quotaexceeded") || strings.Contains(msg, "no space left") || strings.Contains(msg, "entitytoolarge") || strings.Contains(msg, "insufficient storage"):
		return contract.ErrDestinationFull
	case strings.Contains(msg, "no such host") || strings.Contains(msg, "connection refused") || strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "i/o timeout") || strings.Contains(msg, "nosuchbucket") || strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "503") || strings.Contains(msg, "slowdown"):
		return contract.ErrDestinationUnreachable
	}
	return fallback
}

// destinationSide reports whether a backup error came from the repository,
// not from the source command.
func destinationSide(err error) bool {
	code := classifyDest(err, "")
	return code != ""
}

// statsFor reads repository id, size and snapshot count.
func (r *Runner) statsFor(ctx context.Context, repo *restic.Repo) (*contract.DestStatus, *string, *int64) {
	ds := &contract.DestStatus{}
	if cfg, err := repo.RepoConfig(ctx); err == nil {
		id := cfg.ID
		ds.RepositoryID = &id
	}
	if n, err := repo.RawSize(ctx); err == nil {
		ds.RepositoryBytes = &n
	}
	if snaps, err := repo.Snapshots(ctx, "env:"+r.Env.Environment); err == nil {
		ds.SnapshotCount = len(snaps)
	}
	return ds, ds.RepositoryID, ds.RepositoryBytes
}
