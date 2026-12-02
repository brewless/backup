package kit

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/contract/schematest"
	"github.com/brewless/backup/internal/restic"
)

func TestBuildMatchesSchema(t *testing.T) {
	b, _ := schematest.ReadExample("plan.json")
	var p contract.Plan
	json.Unmarshal(b, &p)
	es, _ := schematest.ReadExample("env-snapshot.json")
	var env contract.EnvSnapshot
	json.Unmarshal(es, &env)
	now := time.Date(2026, 12, 2, 2, 41, 0, 0, time.UTC)
	tags := func(item, kind string, extra ...string) []string {
		return append([]string{"bb", "env:" + p.Environment, "run:r1", "item:" + item, "kind:" + kind}, extra...)
	}
	snaps := []restic.Snapshot{
		{ID: strings.Repeat("a", 64), Time: now, Paths: []string{"/db/privasearch-production.sql"}, Tags: tags(p.Items[0].ID, "database", "part:data")},
		{ID: strings.Repeat("d", 64), Time: now, Paths: []string{"/db/privasearch-production.meta.json"}, Tags: tags(p.Items[0].ID, "database", "part:meta")},
		{ID: strings.Repeat("b", 64), Time: now, Paths: []string{"/work/src/buckets/privasearch-production-originals"}, Tags: tags(p.Items[1].ID, "bucket")},
		{ID: strings.Repeat("c", 64), Time: now, Paths: []string{"/dev/shm/x/config"}, Tags: append(tags(p.Environment, "config"), "pinned")},
		{ID: strings.Repeat("f", 64), Time: now, Paths: []string{"/build/40f13e10683f.tar"}, Tags: tags(p.Environment, "build", "part:build", "git:40f13e10683f")},
	}
	v := "0.8.0"
	gov := "governance"
	in := Input{
		Plan: &p, EnvSnapshot: &env, Snapshots: snaps, Now: now,
		Repositories: []contract.RecoveryRepo{{Destination: p.Destinations[0].ID, Role: "primary", Kind: "scaleway", Endpoint: "https://s3.nl-ams.scw.cloud", Region: "nl-ams", Bucket: "b", Prefix: "repo", RepositoryID: strings.Repeat("e", 64), Format: 2, Immutable: &gov}},
		Metas:        map[string]DBMeta{p.Items[0].ID: {ServerVersion: "16.4", Extensions: []contract.Extension{{Name: "vector", Version: &v}}, Bytes: 42}},
		Tools:        map[string]string{"restic": "0.20.0", "rclone": "1.76.0", "pg_restore": "18.1"},
		BuildBytes:   73400320,
	}
	r := Build(in)
	raw, hash := JSON(r)
	if err := schematest.Validate("recovery", raw); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	if !strings.HasPrefix(hash, "sha256:") || len(r.Points) != 1 || !r.Points[0].Pinned || len(r.Points[0].Snapshots) != 5 {
		t.Fatalf("%+v", r.Points)
	}
	for _, s := range []string{"privasearch-production-backups", "app_backup_bucket"} {
		if !strings.Contains(string(raw), s) {
			t.Errorf("recovery.json lacks %s", s)
		}
	}
	md, err := Markdown(r, in.Repositories[0])
	if err != nil {
		t.Fatal(err)
	}
	bc := r.Configuration.BuildContext
	if bc == nil || bc.GitSHA != "40f13e10683f" || bc.Path != "build/40f13e10683f.tar" || bc.Bytes == nil || *bc.Bytes != 73400320 {
		t.Fatalf("build context: %+v", bc)
	}
	for _, s := range r.Points[0].Snapshots {
		if s.Part == "build" && (s.Name != "build" || s.Kind != "build" || s.Item != p.Environment) {
			t.Fatalf("build snapshot in the point: %+v", s)
		}
	}
	for _, s := range []string{"restic -o s3.bucket-lookup=dns -o s3.region=nl-ams snapshots", "s3:https://s3.nl-ams.scw.cloud/b/repo", "vector 0.8.0", "Object Lock (governance)", "run:r1", "Build from the stored source", "restic dump latest /build/40f13e10683f.tar --tag kind:build"} {
		if !strings.Contains(string(md), s) {
			t.Errorf("RECOVERY.md lacks %q", s)
		}
	}
	if strings.Contains(string(md), "<no value>") {
		t.Error("template hole")
	}
}

func TestRoot(t *testing.T) {
	for in, want := range map[string]string{"repo": "", "/repo/": "", "a/b": "a/", "x/y/z": "x/y/"} {
		if got := Root(in); got != want {
			t.Errorf("%s: %q", in, got)
		}
	}
}
