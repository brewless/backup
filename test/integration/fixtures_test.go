//go:build integration

package integration

// Backward compatibility (BL-388 §12.1): every release adds a small
// repository to testdata/fixtures/<release>/, made by that release's
// runner. TestFixtures restores every one of them with the current
// binary, so a new release can still read every older layout.
//
// Make the fixture of a release (in the it container, see scripts/it.sh):
//   BB_IT_WRITE_FIXTURE=v1.0.0 scripts/it.sh -run TestWriteFixture

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/brewless/backup/internal/contract"
)

// fixturePassword opens the fixture repositories. It protects nothing:
// the fixtures hold synthetic data only.
const fixturePassword = "brewless-backup fixture, not a secret"

type expected struct {
	Release  string            `json:"release"`
	Layout   int               `json:"layout"`
	Database string            `json:"database"`
	Bucket   string            `json:"bucket"`
	Files    map[string]string `json:"files"` // path → sha256 of the restored file
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestWriteFixture(t *testing.T) {
	release := os.Getenv("BB_IT_WRITE_FIXTURE")
	if release == "" {
		t.Skip("set BB_IT_WRITE_FIXTURE=<release>")
	}
	servers := pgServers(t)
	e, it, _ := dbEnv(t, servers[0].host, 50)
	it.Name = "fixture-db"
	e.plan.Items[0] = it
	src := "fixture-" + randHex(3)
	bucket(t, src, "", 0)
	c := admin(t)
	for k, v := range map[string]string{"a.txt": "alpha", "img/b.bin": "beta\x00\x01", "deep/x/y/c.json": `{"c":3}`} {
		c.Put(t.Context(), src, k, []byte(v), nil)
	}
	e.plan.Items = append(e.plan.Items, contract.Item{ID: ulid(), Kind: "bucket", Name: src, Region: "fr-par", Exclude: []string{}, Shard: "none"})
	p := e.destination("primary", "", 0)
	e.writePlan()
	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.stdout)
	}
	dir, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "fixtures", release))
	os.RemoveAll(dir)
	os.MkdirAll(dir, 0o755)
	repo := filepath.Join(dir, "repo")
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + e.work, "RESTIC_REPOSITORY=" + repo, "RESTIC_PASSWORD=" + fixturePassword,
		"RESTIC_FROM_REPOSITORY=s3:" + p.Endpoint + "/" + p.Bucket + "/" + p.Prefix, "RESTIC_FROM_PASSWORD=" + e.password,
		"AWS_ACCESS_KEY_ID=" + os.Getenv("BB_IT_S3_ACCESS"), "AWS_SECRET_ACCESS_KEY=" + os.Getenv("BB_IT_S3_SECRET")}
	for _, args := range [][]string{
		{"init", "--repository-version", "2", "--copy-chunker-params"},
		{"copy", "-o", "s3.bucket-lookup=path"},
	} {
		cmd := exec.Command("restic", append(args, "--no-cache")...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("restic %v: %v %s", args, err, out)
		}
	}
	kit, _, _ := c.GetBytes(t.Context(), p.Bucket, "recovery.json")
	os.WriteFile(filepath.Join(dir, "recovery.json"), kit, 0o644)
	exp := readFixture(t, dir, "fixture-db", src)
	exp.Release, exp.Layout = release, 1
	b, _ := json.MarshalIndent(exp, "", "  ")
	os.WriteFile(filepath.Join(dir, "expected.json"), append(b, '\n'), 0o644)
	t.Logf("fixture written to %s", dir)
}

// readFixture restores everything of a fixture with the current binary.
func readFixture(t *testing.T, dir, database, bucket string) expected {
	t.Helper()
	out := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command(binary(t), append([]string{"recover", "--repo", filepath.Join(dir, "repo")}, args...)...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + out, "RESTIC_PASSWORD=" + fixturePassword}
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("recover %v: %v\n%s", args, err, b)
		}
	}
	run("snapshots")
	run("database", database, "--output", filepath.Join(out, "db.sql"))
	run("config", "--target-dir", filepath.Join(out, "cfg"))
	run("bucket", bucket, "--target-dir", filepath.Join(out, "b"))
	files := map[string]string{}
	filepath.Walk(out, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			rel, _ := filepath.Rel(out, path)
			b, _ := os.ReadFile(path)
			files[rel] = sum(b)
		}
		return nil
	})
	return expected{Database: database, Bucket: bucket, Files: files}
}

func TestFixtures(t *testing.T) {
	dirs, _ := filepath.Glob(filepath.Join("..", "..", "testdata", "fixtures", "*", "expected.json"))
	if len(dirs) == 0 {
		t.Fatal("no fixture repositories in testdata/fixtures")
	}
	sort.Strings(dirs)
	for _, f := range dirs {
		dir := filepath.Dir(f)
		t.Run(filepath.Base(dir), func(t *testing.T) {
			var exp expected
			b, _ := os.ReadFile(f)
			if err := json.Unmarshal(b, &exp); err != nil {
				t.Fatal(err)
			}
			got := readFixture(t, dir, exp.Database, exp.Bucket)
			for path, want := range exp.Files {
				if got.Files[path] != want {
					t.Errorf("%s: %s, want %s", path, got.Files[path], want)
				}
			}
			if len(got.Files) != len(exp.Files) {
				var names []string
				for k := range got.Files {
					names = append(names, k)
				}
				t.Errorf("restored %d files, expected %d: %s", len(got.Files), len(exp.Files), strings.Join(names, ", "))
			}
		})
	}
}
