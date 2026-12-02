// Package sweep removes what the nightly end-to-end run (test/e2e,
// nightly-e2e.yml) leaves behind in Brewless's test accounts: buckets named
// brewless-e2e-<8 hex>-<part> and, in the shared Bunny bucket, prefixes
// e2e-<8 hex>/. A run's repository bucket has a one-day Governance lock,
// so it cannot be emptied the same night; the next nights' sweep removes
// it once it is older than the given age.
//
// It only ever touches those names, and only things older than the age.
// It is not part of the runner binary.
package sweep

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/brewless/backup/internal/s3"
)

// BucketName matches the buckets test/e2e makes.
var BucketName = regexp.MustCompile(`^brewless-e2e-[0-9a-f]{8}-[a-z0-9-]{1,20}$`)

// PrefixName matches the prefixes test/e2e uses in the shared Bunny bucket.
var PrefixName = regexp.MustCompile(`^e2e-[0-9a-f]{8}/$`)

// Result says what a sweep removed and what it left, with the reason.
type Result struct {
	Removed []string
	Kept    map[string]string
}

func (r *Result) keep(name string, err error) {
	if r.Kept == nil {
		r.Kept = map[string]string{}
	}
	r.Kept[name] = err.Error()
}

// Buckets removes every e2e bucket created before now-age: all versions and
// delete markers (bypassing a Governance lock), unfinished uploads, then the
// bucket. A bucket that cannot be emptied yet (Compliance, or a lock the key
// may not bypass) is kept and named in Kept; the next sweep tries again.
func Buckets(ctx context.Context, c *s3.Client, now time.Time, age time.Duration) (Result, error) {
	var res Result
	buckets, err := c.ListBuckets(ctx)
	if err != nil {
		return res, fmt.Errorf("listing buckets: %w", err)
	}
	for _, b := range buckets {
		if !BucketName.MatchString(b.Name) || !b.CreationDate.Before(now.Add(-age)) {
			continue
		}
		if err := emptyBucket(ctx, c, b.Name); err != nil {
			res.keep(b.Name, err)
			continue
		}
		if err := c.DeleteBucket(ctx, b.Name); err != nil {
			res.keep(b.Name, err)
			continue
		}
		res.Removed = append(res.Removed, b.Name)
	}
	return res, nil
}

func emptyBucket(ctx context.Context, c *s3.Client, bucket string) error {
	uploads, err := c.Uploads(ctx, bucket)
	if err != nil && !s3.IsStatus(err, 501) {
		return fmt.Errorf("listing uploads: %w", err)
	}
	for _, u := range uploads {
		c.AbortUpload(ctx, bucket, u)
	}
	versions, err := c.ListVersions(ctx, bucket, "")
	if err != nil {
		return fmt.Errorf("listing versions: %w", err)
	}
	var first error
	failed := 0
	for _, v := range versions {
		if err := c.DeleteVersion(ctx, bucket, v.Key, v.VersionID, true); err != nil && !s3.IsNotFound(err) {
			failed++
			if first == nil {
				first = err
			}
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d versions not removed (still locked?): %w", failed, len(versions), first)
	}
	return nil
}

// Prefixes removes, in a bucket shared by many runs (Bunny's, which has no
// versioning), every e2e-<hex>/ prefix whose newest object is older than
// now-age.
func Prefixes(ctx context.Context, c *s3.Client, bucket string, now time.Time, age time.Duration) (Result, error) {
	var res Result
	prefixes, err := c.Prefixes(ctx, bucket, "")
	if err != nil {
		return res, fmt.Errorf("listing %s: %w", bucket, err)
	}
	for _, p := range prefixes {
		if !PrefixName.MatchString(p) {
			continue
		}
		var keys []string
		var newest time.Time
		err := c.List(ctx, bucket, p, func(it s3.ListItem) error {
			keys = append(keys, it.Key)
			if it.LastModified.After(newest) {
				newest = it.LastModified
			}
			return nil
		})
		if err != nil {
			res.keep(p, err)
			continue
		}
		if !newest.Before(now.Add(-age)) {
			continue
		}
		var first error
		for _, k := range keys {
			if err := c.Delete(ctx, bucket, k); err != nil && first == nil {
				first = err
			}
		}
		if first != nil {
			res.keep(p, first)
			continue
		}
		res.Removed = append(res.Removed, p)
	}
	return res, nil
}
