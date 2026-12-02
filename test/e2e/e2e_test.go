//go:build e2e

// Package e2e runs the runner against the real Scaleway and Bunny test
// accounts (nightly-e2e.yml, not switched on). It creates buckets named
// brewless-e2e-<random> in the test project only, with a one-day Object
// Lock. TestSweep, which nightly-e2e.yml runs first, removes e2e buckets
// and Bunny prefixes older than two days.
package e2e

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/s3"
	"github.com/brewless/backup/internal/sweep"
	"github.com/brewless/backup/internal/webhook"
)

func env(t *testing.T, k string) string {
	v := os.Getenv(k)
	if v == "" {
		t.Skipf("%s not set", k)
	}
	return v
}

func rnd() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func ulid() string {
	const a = "0123456789abcdefghjkmnpqrstvwxyz"
	b := make([]byte, 26)
	rand.Read(b)
	for i := range b {
		b[i] = a[int(b[i])%32]
	}
	b[0] = '0'
	return string(b)
}

func TestScalewayAndBunny(t *testing.T) {
	ak, sk := env(t, "BB_E2E_SCW_ACCESS_KEY"), env(t, "BB_E2E_SCW_SECRET_KEY")
	project := env(t, "BB_E2E_SCW_PROJECT_ID")
	bak, bsk := env(t, "BB_E2E_BUNNY_ACCESS_KEY"), env(t, "BB_E2E_BUNNY_SECRET_KEY")
	region := os.Getenv("BB_E2E_REGION")
	if region == "" {
		region = "fr-par"
	}
	other := map[string]string{"fr-par": "nl-ams"}[region]
	if other == "" {
		other = "fr-par"
	}
	ctx := context.Background()
	src := s3.New(s3.ScalewayEndpoint(region), region, ak, sk, false)
	dst := s3.New(s3.ScalewayEndpoint(other), other, ak, sk, false)
	id := rnd()
	state, source, primary := "brewless-e2e-"+id+"-state", "brewless-e2e-"+id+"-src", "brewless-e2e-"+id+"-repo"
	for _, b := range []struct {
		c    *s3.Client
		name string
		lock bool
	}{{src, state, false}, {src, source, false}, {dst, primary, true}} {
		if err := b.c.CreateBucket(ctx, b.name, b.lock); err != nil {
			t.Fatalf("bucket %s: %v", b.name, err)
		}
		if b.lock {
			if err := b.c.PutObjectLock(ctx, b.name, "governance", 1); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := 0; i < 50; i++ {
		src.Put(ctx, source, "obj/"+rnd()+".txt", []byte("e2e "+id), &s3.PutOptions{ContentType: "text/plain", Headers: http.Header{"X-Amz-Meta-Run": {id}}})
	}

	secret := env(t, "BB_E2E_WEBHOOK_SECRET")
	var reports [][]byte
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, r.ContentLength)
		r.Body.Read(b)
		if webhook.Verify(secret, r.Header.Get("X-Brewless-Timestamp"), r.Header.Get("X-Brewless-Signature"), b, time.Now()) == nil {
			reports = append(reports, b)
		}
		w.WriteHeader(204)
	}))
	defer hook.Close()

	envID := ulid()
	bunny := contract.Destination{ID: ulid(), Role: "secondary", Kind: "bunny", Region: "de", Endpoint: "https://storage.bunnycdn.com",
		Bucket: os.Getenv("BB_E2E_BUNNY_BUCKET"), Prefix: "e2e-" + id, PathStyle: true, Retention: &contract.Retention{Last: 3}}
	plan := contract.Plan{Version: 1, Organisation: "brewless", Environment: envID, Application: "e2e", EnvironmentSlug: "nightly", Region: region,
		WrittenAt: time.Now().UTC(), Enabled: true, Timezone: "UTC", Schedule: contract.Schedule{Kind: "daily", At: "02:00"},
		Retention: contract.Retention{Last: 3, Daily: 7}, Secrets: false,
		Items:    []contract.Item{{ID: ulid(), Kind: "bucket", Name: source, Region: region, Exclude: []string{}, Shard: "none"}},
		Excluded: []contract.Skipped{}, Unsupported: []contract.Skipped{},
		Destinations: []contract.Destination{{ID: ulid(), Role: "primary", Kind: "scaleway", Region: other, Endpoint: s3.ScalewayEndpoint(other),
			Bucket: primary, Prefix: "repo", Lock: &contract.Lock{Mode: "governance", Days: 1}}},
		Limits: contract.Limits{RunSeconds: 3600, CheckSubsetPercent: 5, FullCheckDay: 1}}
	if bunny.Bucket != "" {
		plan.Destinations = append(plan.Destinations, bunny)
	}
	b, _ := json.Marshal(plan)
	src.Put(ctx, state, envID+"/plan.json", b, nil)
	snap := `{"version":1,"environment":"` + envID + `","written_at":"2026-12-01T00:00:00Z","trigger":"release","manifest":"","manifest_hash":"sha256:` + strings.Repeat("0", 64) + `","settings":{"region":"` + region + `","framework":"laravel"},"resources":[],"release":null,"dns":[],"edge":null,"secret":null}`
	src.Put(ctx, state, envID+"/env-snapshot.json", []byte(snap), nil)

	bin := filepath.Join(t.TempDir(), "brewless-backup")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/brewless-backup").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	work := t.TempDir()
	cmd := exec.Command(bin, "backup", "--trigger", "cli")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + work, "BB_ORGANISATION=brewless", "BB_ENVIRONMENT=" + envID, "BB_REGION=" + region,
		"BB_PROJECT_ID=" + project, "BB_STATE_BUCKET=" + state, "BB_STATE_REGION=" + region, "BB_STATE_PREFIX=" + envID + "/",
		"BB_ACCESS_KEY=" + ak, "BB_SECRET_KEY=" + sk, "BB_REPOSITORY_PASSWORD=e2e-" + id + "-" + rnd() + rnd(),
		"BB_WEBHOOK_URL=" + hook.URL, "BB_WEBHOOK_SECRET=" + secret, "BB_DEV_WORK_DIR=" + work,
		"BB_DEST_" + strings.ToUpper(bunny.ID) + "_ACCESS_KEY=" + bak, "BB_DEST_" + strings.ToUpper(bunny.ID) + "_SECRET_KEY=" + bsk}
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if len(reports) < 2 {
		t.Fatalf("reports: %d", len(reports))
	}
	if _, _, err := dst.GetBytes(ctx, primary, "recovery.json"); err != nil {
		t.Fatalf("kit: %v", err)
	}
}

// TestSweep removes what earlier nights left: brewless-e2e-* buckets in
// both regions TestScalewayAndBunny uses, and e2e-<hex>/ prefixes in the
// Bunny bucket, once they are two days old (the repository's Governance
// lock is one day). nightly-e2e.yml runs it before the end-to-end test.
func TestSweep(t *testing.T) {
	ak, sk := env(t, "BB_E2E_SCW_ACCESS_KEY"), env(t, "BB_E2E_SCW_SECRET_KEY")
	const age = 48 * time.Hour
	ctx := context.Background()
	now := time.Now()
	failed := false
	report := func(where string, res sweep.Result, err error) {
		if err != nil {
			t.Errorf("%s: %v", where, err)
			return
		}
		t.Logf("%s: removed %d: %v", where, len(res.Removed), res.Removed)
		for name, why := range res.Kept {
			t.Logf("%s: kept %s: %s", where, name, why)
			failed = true
		}
	}
	for _, r := range []string{"fr-par", "nl-ams"} {
		res, err := sweep.Buckets(ctx, s3.New(s3.ScalewayEndpoint(r), r, ak, sk, false), now, age)
		report("scaleway "+r, res, err)
	}
	if b := os.Getenv("BB_E2E_BUNNY_BUCKET"); b != "" {
		c := s3.New("https://storage.bunnycdn.com", "de", env(t, "BB_E2E_BUNNY_ACCESS_KEY"), env(t, "BB_E2E_BUNNY_SECRET_KEY"), true)
		res, err := sweep.Prefixes(ctx, c, b, now, age)
		report("bunny "+b, res, err)
	}
	// Something older than two days that could not be removed is worth a
	// look, but it must not keep tonight's run from starting.
	if failed {
		t.Log("some old e2e resources were kept; the next sweep tries again")
	}
}
