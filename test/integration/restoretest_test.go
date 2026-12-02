//go:build integration

package integration

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/s3"
)

// The IAM principal the fake API answers for every key (harness_test.go).
const iamPrincipal = "11111111-1111-4111-8111-111111111111"

// A restore test (BL-402): a backup of a PostgreSQL database and a bucket,
// then `run restore-test` into a temporary database signed in to as the
// restore identity (credentials iam). It passes; a test that expects a
// table the backup lacks fails and names it; and the runner removes
// nothing either way.
func TestRestoreTest(t *testing.T) {
	need(t, "BB_IT_S3", "BB_IT_PG")
	servers := pgServers(t)
	pg := servers[len(servers)-1]
	e, it, src := dbEnv(t, pg.host, 300)
	// Estimates the rows check can compare: reltuples after analyze.
	psql(t, pg.host, src, "analyze")

	// The restore identity as a PostgreSQL role: the IAM principal, the key as password.
	psql(t, pg.host, "postgres", fmt.Sprintf(`do $$ begin if not exists (select from pg_roles where rolname = '%[1]s') then create role "%[1]s" login superuser; end if; end $$; alter role "%[1]s" password '%[2]s'`,
		iamPrincipal, strings.ReplaceAll(os.Getenv("BB_IT_S3_SECRET"), "'", "''")))
	e.vars["BB_DEV_DB_SSLMODE"] = "disable"

	srcBucket := "src-" + randHex(4)
	bucket(t, srcBucket, "", 0)
	ctx := context.Background()
	for i := range 12 {
		k := fmt.Sprintf("dir%d/object-%02d.txt", i%3, i)
		if _, err := admin(t).Put(ctx, srcBucket, k, []byte(strings.Repeat(k, 50+i)), &s3.PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	bItem := contract.Item{ID: ulid(), Kind: "bucket", Name: srcBucket, Region: "fr-par", Exclude: []string{}, Shard: "none"}
	e.plan.Items = append(e.plan.Items, bItem)
	p := e.destination("primary", "", 0)
	e.writePlan()
	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("backup exit %d\n%s", r.code, r.stdout)
	}
	run := e.status().Last.RunID

	target := func() (string, map[string]any) {
		name := "brewless-restore-test-" + randHex(5)
		psql(t, pg.host, "postgres", `create database "`+name+`"`)
		id := "sdb-" + randHex(6)
		e.api.mu.Lock()
		e.api.databases[id] = "postgres://" + pg.host + ":5432/" + name + "?sslmode=require"
		e.api.mu.Unlock()
		return name, map[string]any{"id": ulid(), "kind": "serverless_database", "name": name, "region": "fr-par", "external_id": id, "database": name, "credentials": "iam"}
	}
	tested := func(request string) map[string]any {
		for _, rep := range e.hook.find("restore.tested") {
			if d := rep["data"].(map[string]any); d["request"] == request {
				return d
			}
		}
		t.Fatalf("no restore.tested for %s:\n%s", request, e.hook.all())
		return nil
	}
	check := func(item map[string]any, name string) map[string]any {
		for _, c := range item["checks"].([]any) {
			if c := c.(map[string]any); c["name"] == name {
				return c
			}
		}
		t.Fatalf("no %s check in %v", name, item)
		return nil
	}

	// 1. It passes.
	name, tgt := target()
	req := e.request("restore-test", map[string]any{"restore_test": map[string]any{"point": "run:" + run, "destination": p.ID,
		"databases": []any{map[string]any{"item": it.ID, "target": tgt, "expect_tables": []string{"docs", "extra.t"}, "row_tolerance_percent": 10, "row_minimum": 100}},
		"buckets":   []any{map[string]any{"item": bItem.ID, "sample": 5, "max_object_bytes": 0}}}})
	r := e.run("run", "restore-test", "--request", req)
	if r.code != 0 {
		t.Fatalf("restore-test exit %d\n%s", r.code, r.stdout)
	}
	d := tested(req)
	if d["status"] != "successful" {
		t.Fatalf("status %v: %v", d["status"], d)
	}
	items := d["items"].([]any)
	db, bk := items[0].(map[string]any), items[1].(map[string]any)
	if db["status"] != "passed" || bk["status"] != "passed" {
		t.Fatalf("items: %v", items)
	}
	if c := check(db, "rows"); c["status"] != "passed" || c["expected"].(float64) < 1 {
		t.Fatalf("rows: %v", c)
	}
	if c := check(db, "tables"); c["actual"] != c["expected"] {
		t.Fatalf("tables: %v", c)
	}
	if c := check(bk, "sample"); c["expected"].(float64) != 5 || c["actual"].(float64) != 5 || c["reason"] != "etag_md5" {
		t.Fatalf("sample: %v", c)
	}
	if got := psql(t, pg.host, name, "select count(*) from docs"); got != "300" {
		t.Fatalf("restored rows: %s", got)
	}
	// Counts and table names only: no object key in the report or the log.
	for i := range 12 {
		k := fmt.Sprintf("object-%02d", i)
		if strings.Contains(e.hook.all(), k) || strings.Contains(r.stdout, k) {
			t.Fatalf("an object key reached a report or the log: %s", k)
		}
	}

	// 2. A table the backup does not have: the test fails and names it.
	name2, tgt2 := target()
	req2 := e.request("restore-test", map[string]any{"restore_test": map[string]any{"point": "run:" + run, "destination": p.ID,
		"databases": []any{map[string]any{"item": it.ID, "target": tgt2, "expect_tables": []string{"no_such_table"}, "row_tolerance_percent": 10, "row_minimum": 100}},
		"buckets":   []any{}}})
	r = e.run("run", "restore-test", "--request", req2)
	if r.code != 3 {
		t.Fatalf("a failing restore test exit %d, want 3\n%s", r.code, r.stdout)
	}
	d = tested(req2)
	db = d["items"].([]any)[0].(map[string]any)
	tables := check(db, "tables")
	if d["status"] != "failed" || db["status"] != "failed" || tables["status"] != "failed" || !slices.Contains(tables["tables"].([]any), any("public.no_such_table")) {
		t.Fatalf("failing test: %v", d)
	}

	// The runner removed nothing: both databases stand, with their data; the request files are gone.
	for _, n := range []string{name, name2} {
		if psql(t, pg.host, "postgres", "select count(*) from pg_database where datname = '"+n+"'") != "1" {
			t.Fatalf("the runner removed %s", n)
		}
	}
	if psql(t, pg.host, name2, "select count(*) from docs") != "300" {
		t.Fatal("the failing test's database lost its data")
	}
	for _, id := range []string{req, req2} {
		if _, err := admin(t).Head(ctx, e.state, e.id+"/requests/"+id+".json"); err == nil {
			t.Fatalf("request %s was not deleted", id)
		}
	}
	if n := len(e.snapshots(p, "item:"+bItem.ID)); n != 1 {
		t.Fatalf("the bucket's snapshots changed: %d", n)
	}
}
