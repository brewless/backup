//go:build integration

package integration

import (
	"testing"
	"time"

	"github.com/brewless/backup/internal/contract"
)

// The change feed (contract "Change feed", BL-403): a bucket nothing changed
// in since its newest snapshot is carried, not read again; a change the log
// names makes the next run read it; the full weekday reads it whatever the log says.
func TestChangeFeed(t *testing.T) {
	e := newEnv(t)
	e.password = "runner-key-" + randHex(16)
	e.vars["BB_REPOSITORY_PASSWORD"] = e.password
	e.vars["BB_DEV_WEBHOOK_DELAYS"] = "100ms,100ms"
	e.plan.Secrets = false
	e.writeEnvSnapshot("", 1)
	src := "feed-" + randHex(3)
	bucket(t, src, "", 0)
	c := admin(t)
	for k, v := range map[string]string{"a.txt": "alpha", "img/b.bin": "beta"} {
		c.Put(t.Context(), src, k, []byte(v), nil)
	}
	it := contract.Item{ID: ulid(), Kind: "bucket", Name: src, Region: "fr-par", Exclude: []string{}, Shard: "none"}
	e.plan.Items = []contract.Item{it}
	tomorrow := int(time.Now().In(mustLoc(e.plan.Timezone)).Weekday()+1) % 7
	e.plan.ChangeFeed = &contract.ChangeFeed{Items: []string{it.ID}, FullWeekday: tomorrow}
	p := e.destination("primary", "", 0)
	e.writePlan()

	feedOf := func(n int) map[string]any {
		t.Helper()
		var fins []map[string]any
		for _, f := range e.hook.find("run.finished") {
			if f["data"].(map[string]any)["command"] == "backup" {
				fins = append(fins, f)
			}
		}
		if len(fins) < n {
			t.Fatalf("expected %d runs: %s", n, e.hook.all())
		}
		item := fins[n-1]["data"].(map[string]any)["items"].([]any)[0].(map[string]any)
		f, _ := item["change_feed"].(map[string]any)
		return f
	}

	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("first backup exit %d\n%s", r.code, r.stdout)
	}
	if f := feedOf(1); f["mode"] != "full" || f["reason"] != "first" {
		t.Fatalf("the first run reads in full: %v", f)
	}

	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("second backup exit %d\n%s", r.code, r.stdout)
	}
	if f := feedOf(2); f["carried"] != true {
		t.Fatalf("nothing changed: carried: %v", f)
	}
	if n := len(e.snapshots(p, "item:"+it.ID)); n != 1 {
		t.Fatalf("a carried bucket makes no snapshot, found %d", n)
	}
	// The carried point restores from the snapshot it stands on.
	second := e.hook.find("run.finished")[1]["run_id"].(string)
	req := e.request("dump", map[string]any{"dump": map[string]any{"point": "run:" + second, "destination": p.ID, "item": it.ID,
		"path": "buckets/" + src + "/a.txt", "upload": map[string]any{"bucket": e.state, "key": e.id + "/dl/a.txt", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}}})
	if r := e.run("run", "dump", "--request", req); r.code != 0 {
		t.Fatalf("dump of the carried point exit %d\n%s", r.code, r.stdout)
	}
	if got, _, _ := c.GetBytes(t.Context(), e.state, e.id+"/dl/a.txt"); string(got) != "alpha" {
		t.Fatalf("carried point restored %q", got)
	}

	c.Put(t.Context(), src, "img/c.bin", []byte("gamma"), nil)
	e.api.mu.Lock()
	e.api.logs = []string{`{"bucket":"` + src + `","URI":"/img/c.bin","s3_call":"PutObject","http_status_code":200}`}
	e.api.mu.Unlock()
	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("third backup exit %d\n%s", r.code, r.stdout)
	}
	if f := feedOf(3); f["mode"] != "feed" || f["carried"] != false || f["changes"] != float64(1) {
		t.Fatalf("a logged change is read: %v", f)
	}
	if n := len(e.snapshots(p, "item:"+it.ID)); n != 2 {
		t.Fatalf("expected a second snapshot, found %d", n)
	}

	// A line without a key (a multi-object delete) cannot say where: read in full.
	e.api.mu.Lock()
	e.api.logs = []string{`{"bucket":"` + src + `","URI":"/?delete","s3_call":"DeleteObjects","http_status_code":200}`}
	e.api.mu.Unlock()
	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("fourth backup exit %d\n%s", r.code, r.stdout)
	}
	if f := feedOf(4); f["mode"] != "full" || f["reason"] != "unknown_key" {
		t.Fatalf("%v", f)
	}
}
