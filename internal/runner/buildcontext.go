package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/restic"
)

// The build context (BL-401, contract "Build context and disaster
// recovery"): the source archive of the live release, kept as a snapshot of
// its own so a rebuild in another region needs neither the registry of the
// region that is gone nor the Git provider.

var (
	gitSHARe     = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	sourceKeyRe  = regexp.MustCompile(`^source/[^/]+/[0-9a-f]{7,40}\.tar$`)
	errBuildRead = errors.New("the source archive could not be read to the end")
)

// BuildPath is where the archive sits inside its snapshot.
func BuildPath(sha string) string { return "build/" + sha + ".tar" }

// buildTags are the tags of a build context snapshot. The item is the
// environment, never the release: forget groups by item and part, and a
// tag per release would make every release a group that is never forgotten.
func (r *Runner) buildTags(sha string) []string {
	return r.tags(r.Env.Environment, contract.KindBuild, "part:build", "git:"+sha)
}

// countingReader counts what passes and keeps the first read error, so a
// source that breaks off is never stored as a short archive: restic would
// take the early end of its stdin for the end of the file.
type countingReader struct {
	r   io.Reader
	n   int64
	err error
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if err != nil && !errors.Is(err, io.EOF) && c.err == nil {
		c.err = err
	}
	return n, err
}

// backupBuild streams the archive from the source bucket into the primary
// repository, never through the local disk. A source that cannot be read
// fails the item with source_unreachable; the run then ends partial.
func (r *Runner) backupBuild(ctx context.Context, repo *restic.Repo, primary string, bc *contract.BuildContext) itemOutcome {
	it := contract.Item{ID: r.Env.Environment, Kind: contract.KindBuild, Name: "build"}
	out := itemOutcome{result: newResult(it, r.now())}
	res := &out.result
	fail := func(code string, err error) itemOutcome {
		res.Error = cerr(code, err)
		res.FinishedAt = r.now()
		return out
	}
	if !gitSHARe.MatchString(bc.GitSHA) || !sourceKeyRe.MatchString(bc.Key) || bc.Bucket == "" || bc.Region == "" {
		return fail(contract.ErrPlan, errors.New("the plan's build_context is not a source archive of a commit"))
	}
	obj, err := r.SourceS3(bc.Region).Get(ctx, bc.Bucket, bc.Key)
	if err != nil {
		return fail(contract.ErrSourceUnreachable, fmt.Errorf("reading the source archive of %s: %w", bc.GitSHA, err))
	}
	defer obj.Body.Close()
	in := &countingReader{r: obj.Body}
	sum, err := repo.BackupReader(ctx, BuildPath(bc.GitSHA), r.buildTags(bc.GitSHA), in)
	switch {
	case in.err != nil:
		return fail(contract.ErrSourceUnreachable, fmt.Errorf("%w: %w", errBuildRead, in.err))
	case err != nil && destinationSide(err):
		return fail(classifyDest(err, contract.ErrInternal), err)
	case err != nil:
		return fail(contract.ErrSourceUnreachable, err)
	case obj.Size >= 0 && in.n != obj.Size:
		return fail(contract.ErrSourceUnreachable, fmt.Errorf("%w: %d of %d bytes", errBuildRead, in.n, obj.Size))
	}
	out.snaps = []string{sum.SnapshotID}
	res.SnapshotIDs[primary] = sum.SnapshotID
	res.BytesRead, res.BytesAdded, res.Files = in.n, sum.Added(), 1
	res.Status = contract.StatusSuccessful
	res.FinishedAt = r.now()
	return out
}

// buildSkipped is the result when the deadline passed before the build context.
func (r *Runner) buildSkipped() contract.ItemResult {
	return contract.ItemResult{ID: r.Env.Environment, Kind: contract.KindBuild, Name: "build",
		Status: contract.StatusSkipped, SnapshotIDs: map[string]string{}, StartedAt: r.now(), FinishedAt: r.now(),
		Error: &contract.Error{Code: contract.ErrDeadline, Message: "the run's deadline passed before the build context"}}
}

// itemKey tells the configuration and the build context apart: both carry
// the environment's ULID as their item.
func itemKey(item, kind string) string {
	if kind == contract.KindBuild {
		return item + "#" + contract.KindBuild
	}
	return item
}
