//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/s3"
)

// BL-441, contract "plan.json" source: a Serverless Job cannot mount (no
// CAP_SYS_ADMIN), so a bucket is copied to the job's disk by default; a
// bucket with source mount is mounted by the temporary Instance.
// A copy gives restic the same tree as the mount (paths, sizes, mtimes),
// the same manifest, and so the same restore; sharded too. The copy is
// gone after the run, and a bucket larger than limits.copy_bytes fails
// with source_too_large before anything is copied.
func TestCopySource(t *testing.T) {
	e := newEnv(t)
	e.password = "runner-key-" + randHex(16)
	e.vars["BB_REPOSITORY_PASSWORD"] = e.password
	e.plan.Secrets = false
	e.writeEnvSnapshot("", 1)
	src := "copy-" + randHex(4)
	bucket(t, src, "", 0)
	c := admin(t)
	ctx := t.Context()
	objects := map[string]http.Header{
		"index.html":         {"Content-Type": {"text/html; charset=utf-8"}, "Cache-Control": {"max-age=60"}, "X-Amz-Meta-Owner": {"jasper"}},
		"img/logo.png":       {"Content-Type": {"image/png"}},
		"img/deep/a b ü.txt": {"Content-Type": {"text/plain"}, "X-Amz-Meta-Some_key": {"with underscore"}},
		"docs/report.pdf":    {"Content-Type": {"application/pdf"}},
		"cache/skip.bin":     {"Content-Type": {"application/octet-stream"}},
	}
	for k, h := range objects {
		if _, err := c.Put(ctx, src, k, []byte("content of "+k+strings.Repeat("!", len(k)*50)), &s3.PutOptions{Headers: h}); err != nil {
			t.Fatal(err)
		}
	}
	// rclone writes an mtime of its own into object metadata; the mount
	// ignores it (--use-server-modtime), so the copy must too.
	if _, err := c.Put(ctx, src, "img/old.txt", []byte("old"), &s3.PutOptions{Headers: http.Header{"X-Amz-Meta-Mtime": {"1000000000"}}}); err != nil {
		t.Fatal(err)
	}
	item := func(source, shard string) contract.Item {
		return contract.Item{ID: ulid(), Kind: "bucket", Name: src, Region: "fr-par", Exclude: []string{"cache/"}, Shard: shard, Source: source}
	}
	mount, copied, mountShards, copiedShards := item("mount", "none"), item("", "none"), item("mount", "prefix"), item("copy", "prefix")
	e.plan.Items = []contract.Item{mount, copied, mountShards, copiedShards}
	p := e.destination("primary", "", 0)
	e.writePlan()

	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("backup exit %d\n%s", r.code, r.stdout)
	}
	// The job leaves the mount items to the temporary Instance.
	runID := e.hook.find("run.finished")[0]["run_id"].(string)
	if r := e.run("backup", "--source", "mount", "--run", runID); r.code != 0 {
		t.Fatalf("Instance backup exit %d\n%s", r.code, r.stdout)
	}
	if left, _ := filepath.Glob(filepath.Join(e.work, "src", "buckets", "*", "*")); len(left) > 0 {
		t.Fatalf("the copy was left on disk: %v", left)
	}

	// The tree restic stored: every file's path, size and mtime.
	tree := func(it contract.Item) []string {
		t.Helper()
		var out []string
		for _, s := range e.snapshots(p, "item:"+it.ID) {
			ls, err := e.restic(p, e.password, "ls", "--json", s["id"].(string))
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range bytes.Split(ls, []byte("\n")) {
				var n struct {
					Type, Path, Mtime string
					Size              int64
				}
				if json.Unmarshal(line, &n) != nil || n.Type != "file" {
					continue
				}
				if strings.HasPrefix(n.Path, "/manifest/") {
					// Written by the runner at its own time; compared by content below.
					dump, err := e.restic(p, e.password, "dump", s["id"].(string), n.Path)
					if err != nil {
						t.Fatal(err)
					}
					out = append(out, n.Path+" "+string(dump))
					continue
				}
				mt, _ := time.Parse(time.RFC3339Nano, n.Mtime)
				out = append(out, n.Path+" "+itoa(n.Size)+" "+mt.UTC().Format(time.RFC3339))
			}
		}
		sort.Strings(out)
		return out
	}
	for _, pair := range [][2]contract.Item{{mount, copied}, {mountShards, copiedShards}} {
		m, cp := tree(pair[0]), tree(pair[1])
		if len(m) < 5 || strings.Join(m, "\n") != strings.Join(cp, "\n") {
			t.Fatalf("shard %s: the copy's tree differs from the mount's\nmount:\n%s\ncopy:\n%s", pair[0].Shard, strings.Join(m, "\n"), strings.Join(cp, "\n"))
		}
	}
	for _, line := range tree(copied) {
		if strings.Contains(line, "/cache/") {
			t.Errorf("excluded object copied: %s", line)
		}
		if strings.Contains(line, "img/old.txt") && strings.Contains(line, " 2001-") {
			t.Errorf("the copy took rclone's mtime metadata, not LastModified: %s", line)
		}
	}

	// The same restore: objects and metadata, from the copy.
	restored := "restored-" + randHex(4)
	bucket(t, restored, "", 0)
	req := e.request("restore", map[string]any{"restore": map[string]any{
		"point": "run:" + runID, "destination": p.ID, "item": copied.ID, "paths": []string{},
		"target": map[string]any{"id": ulid(), "kind": "bucket", "name": restored, "region": "fr-par"}, "overwrite": false}})
	if r := e.run("run", "restore", "--request", req); r.code != 0 {
		t.Fatalf("restore exit %d\n%s", r.code, r.stdout)
	}
	for k, h := range objects {
		got, _, err := c.GetBytes(ctx, restored, k)
		if strings.HasPrefix(k, "cache/") {
			if err == nil {
				t.Errorf("excluded %s was restored", k)
			}
			continue
		}
		if err != nil || string(got) != "content of "+k+strings.Repeat("!", len(k)*50) {
			t.Fatalf("%s: %v", k, err)
		}
		hh, _ := c.Head(ctx, restored, k)
		for name := range h {
			if hh.Get(name) != h.Get(name) {
				t.Errorf("%s: %s is %q, want %q", k, name, hh.Get(name), h.Get(name))
			}
		}
	}

	// The second run reads only what changed: one new object.
	c.Put(ctx, src, "img/new.txt", []byte("new object"), nil)
	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("second backup exit %d\n%s", r.code, r.stdout)
	}
	fins := e.hook.find("run.finished")
	for _, it := range fins[len(fins)-1]["data"].(map[string]any)["items"].([]any) {
		m := it.(map[string]any)
		if m["id"] == copied.ID && m["bytes_added"].(float64) > 64<<10 {
			t.Errorf("the second copy added %v bytes for one small object", m["bytes_added"])
		}
	}

	// Too large for the job's disk: refused, nothing copied.
	e.plan.Items = []contract.Item{copied}
	e.plan.Limits.CopyBytes = 100
	e.writePlan()
	r := e.run("backup")
	fins = e.hook.find("run.finished")
	last := fins[len(fins)-1]["data"].(map[string]any)["items"].([]any)[0].(map[string]any)
	if r.code != 2 || last["status"] != "failed" || last["error"].(map[string]any)["code"] != contract.ErrSourceTooLarge ||
		!strings.Contains(last["error"].(map[string]any)["message"].(string), "limits.copy_bytes") {
		t.Fatalf("too large: exit %d, item %v\n%s", r.code, last, r.stdout)
	}
	if strings.Contains(r.stdout, `"tool":"rclone"`) {
		t.Fatalf("rclone ran for a bucket that does not fit:\n%s", r.stdout)
	}
	if _, err := os.Stat(filepath.Join(e.work, "src", "buckets", src)); err == nil {
		t.Fatal("a refused copy left a folder")
	}
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
