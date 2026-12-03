//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"testing"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/contract/schematest"
)

// buildEnv is an environment with a source bucket that holds the archive of
// a release, as SourceStore leaves it after a deploy (BL-401).
func buildEnv(t *testing.T) (*env, string) {
	e := newEnv(t)
	e.plan.Secrets = false
	e.password = "runner-key-" + randHex(16)
	e.vars["BB_REPOSITORY_PASSWORD"] = e.password
	e.vars["BB_DEV_WEBHOOK_DELAYS"] = "100ms,100ms"
	e.writeEnvSnapshot("", 1)
	src := "source-" + randHex(4)
	bucket(t, src, "", 0)
	return e, src
}

// release puts a source archive of a commit in the source bucket and names it in the plan.
func (e *env) release(src, sha string, size int) []byte {
	e.t.Helper()
	archive := make([]byte, size)
	rand.Read(archive)
	key := "source/app/" + sha + ".tar"
	if _, err := admin(e.t).Put(context.Background(), src, key, archive, nil); err != nil {
		e.t.Fatal(err)
	}
	e.plan.BuildContext = &contract.BuildContext{Release: ulid(), GitSHA: sha, Region: "fr-par", Bucket: src, Key: key}
	e.writePlan()
	return archive
}

func finishedItem(t *testing.T, e *env, kind string) map[string]any {
	t.Helper()
	fins := e.hook.find("run.finished")
	if len(fins) == 0 {
		t.Fatalf("no run.finished\n%s", e.hook.all())
	}
	data := fins[len(fins)-1]["data"].(map[string]any)
	for _, it := range data["items"].([]any) {
		if m := it.(map[string]any); m["kind"] == kind {
			return m
		}
	}
	t.Fatalf("no %s item in the report", kind)
	return nil
}

// The build context is streamed from the source bucket into its own
// snapshot under the environment's item, with part and git tags; the
// report, the kit and a plain restic dump all find it.
func TestBuildContext(t *testing.T) {
	e, src := buildEnv(t)
	p := e.destination("primary", "", 0)
	sha := "40f13e10683f40f13e10683f40f13e10683f40f1"
	archive := e.release(src, sha, 3<<20)
	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.stdout)
	}

	item := finishedItem(t, e, "build")
	if item["status"] != "successful" || item["id"] != e.id || int(item["bytes_read"].(float64)) != len(archive) {
		t.Fatalf("build item: %v", item)
	}
	snaps := e.snapshots(p, "kind:build", "part:build", "git:"+sha, "item:"+e.id)
	if len(snaps) != 1 {
		t.Fatalf("%d build snapshots", len(snaps))
	}
	out, err := e.restic(p, e.password, "dump", snaps[0]["id"].(string), "/build/"+sha+".tar")
	if err != nil || !bytes.Equal(out, archive) {
		t.Fatalf("dump of the build context: %v, %d bytes of %d", err, len(out), len(archive))
	}

	kit := e.stateJSON("kit/recovery.json", nil)
	if err := schematest.Validate("recovery", kit); err != nil {
		t.Fatalf("recovery.json: %v\n%s", err, kit)
	}
	var rec contract.Recovery
	json.Unmarshal(kit, &rec)
	bc := rec.Configuration.BuildContext
	if bc == nil || bc.GitSHA != sha || bc.Path != "build/"+sha+".tar" {
		t.Fatalf("kit build context: %+v", bc)
	}
	var part bool
	for _, s := range rec.Points[0].Snapshots {
		part = part || (s.Part == "build" && s.Kind == "build" && s.Item == e.id)
	}
	if !part {
		t.Fatalf("newest point without its build snapshot: %+v", rec.Points[0])
	}

	// A variables restore of the point still takes the configuration, not the build context.
	cfg := e.snapshots(p, "kind:config", "item:"+e.id)
	if len(cfg) != 1 {
		t.Fatalf("%d configuration snapshots", len(cfg))
	}
}

// A source archive that is gone fails only the build item: the run is
// partial and every data item and the configuration stand.
func TestBuildContextUnreachable(t *testing.T) {
	e, src := buildEnv(t)
	e.destination("primary", "", 0)
	e.release(src, "1234567", 1024)
	if err := admin(t).Delete(context.Background(), src, "source/app/1234567.tar"); err != nil {
		t.Fatal(err)
	}
	if r := e.run("backup"); r.code != 2 {
		t.Fatalf("exit %d, want 2 (partial)\n%s", r.code, r.stdout)
	}
	item := finishedItem(t, e, "build")
	if item["status"] != "failed" || item["error"].(map[string]any)["code"] != contract.ErrSourceUnreachable {
		t.Fatalf("build item: %v", item)
	}
	if cfg := finishedItem(t, e, "config"); cfg["status"] != "successful" {
		t.Fatalf("configuration: %v", cfg)
	}
}

// forget keeps the configuration and the build context apart, though both
// carry the environment's ULID as item: four releases with keep-last 3
// leave three of each, and never a configuration forgotten for a build.
func TestBuildContextRetention(t *testing.T) {
	e, src := buildEnv(t)
	// keep-last alone: restic keeps the oldest snapshot as well while a daily
	// policy has fewer days than it asks for.
	e.plan.Retention = contract.Retention{Last: 3}
	p := e.destination("primary", "", 0)
	for _, sha := range []string{"aaaaaaa", "bbbbbbb", "ccccccc", "ddddddd"} {
		e.release(src, sha, 64<<10)
		if r := e.run("backup"); r.code != 0 {
			t.Fatalf("exit %d\n%s", r.code, r.stdout)
		}
	}
	m := e.run("maintain")
	if m.code != 0 {
		t.Fatalf("maintain exit %d\n%s", m.code, m.stdout)
	}
	builds := e.snapshots(p, "item:"+e.id, "kind:build")
	configs := e.snapshots(p, "item:"+e.id, "kind:config")
	if len(builds) != 3 || len(configs) != 3 {
		t.Fatalf("after forget: %d build, %d configuration snapshots\n%s", len(builds), len(configs), m.stdout)
	}
	for _, s := range builds {
		for _, tg := range s["tags"].([]any) {
			if tg == "git:aaaaaaa" {
				t.Fatal("the oldest release's build context was kept over a newer one")
			}
		}
	}
}
