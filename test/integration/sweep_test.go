//go:build integration

package integration

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/brewless/backup/internal/s3"
	"github.com/brewless/backup/internal/sweep"
)

// BL-441: the nightly e2e sweep removes old brewless-e2e-* buckets, also
// with a Governance lock, and nothing else; in a shared bucket it removes
// old e2e-<hex>/ prefixes only.
func TestE2ESweep(t *testing.T) {
	need(t, "BB_IT_S3")
	ctx := context.Background()
	c := admin(t)
	id := randHex(4)
	plain, locked, compliance := "brewless-e2e-"+id+"-src", "brewless-e2e-"+id+"-repo", "brewless-e2e-"+id+"-cmp"
	other := "dest-" + randHex(4) // a name the sweep must leave alone
	bucket(t, plain, "", 0)
	bucket(t, locked, "governance", 1)
	bucket(t, compliance, "compliance", 1)
	bucket(t, other, "", 0)
	for _, b := range []string{plain, locked, compliance, other} {
		for i := 0; i < 3; i++ {
			if _, err := c.Put(ctx, b, "repo/data/"+randHex(4), []byte("x"), nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	c.Delete(ctx, locked, "repo/data/none") // a delete marker too

	// Young buckets stay.
	res, err := sweep.Buckets(ctx, c, time.Now(), 48*time.Hour)
	if err != nil || len(res.Removed) != 0 {
		t.Fatalf("a sweep of young buckets removed %v (%v)", res.Removed, err)
	}
	// Three days later: the e2e buckets go, the compliance one is kept
	// (its lock cannot be bypassed), the other name is not looked at.
	res, err = sweep.Buckets(ctx, c, time.Now().Add(72*time.Hour), 48*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(res.Removed, plain) || !slices.Contains(res.Removed, locked) {
		t.Fatalf("removed %v, kept %v", res.Removed, res.Kept)
	}
	if _, ok := res.Kept[compliance]; !ok || slices.Contains(res.Removed, compliance) {
		t.Fatalf("the compliance bucket: removed %v, kept %v", res.Removed, res.Kept)
	}
	for _, b := range res.Removed {
		if !sweep.BucketName.MatchString(b) {
			t.Fatalf("the sweep removed %s", b)
		}
	}
	buckets, _ := c.ListBuckets(ctx)
	names := []string{}
	for _, b := range buckets {
		names = append(names, b.Name)
	}
	if slices.Contains(names, plain) || slices.Contains(names, locked) || !slices.Contains(names, other) || !slices.Contains(names, compliance) {
		t.Fatalf("buckets after the sweep: %v", names)
	}

	// The shared bucket (Bunny's): only e2e-<hex>/ prefixes, only old ones.
	shared := "shared-" + randHex(4)
	bucket(t, shared, "", 0)
	old, keep := "e2e-"+randHex(4)+"/", "app/"
	for _, k := range []string{old + "config", old + "data/a", keep + "x"} {
		c.Put(ctx, shared, k, []byte("x"), nil)
	}
	if res, _ := sweep.Prefixes(ctx, c, shared, time.Now(), 48*time.Hour); len(res.Removed) != 0 {
		t.Fatalf("young prefixes removed: %v", res.Removed)
	}
	res, err = sweep.Prefixes(ctx, c, shared, time.Now().Add(72*time.Hour), 48*time.Hour)
	if err != nil || len(res.Removed) != 1 || res.Removed[0] != old {
		t.Fatalf("prefix sweep: %v %v", res, err)
	}
	left := 0
	c.List(ctx, shared, "", func(it s3.ListItem) error { left++; return nil })
	if left != 1 {
		t.Fatalf("%d objects left in the shared bucket, want 1", left)
	}
}
