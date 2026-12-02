//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/contract/schematest"
	"github.com/brewless/backup/internal/keys"
	"github.com/brewless/backup/internal/s3"
)

func pgDumpCustom(t *testing.T, host, db string) []byte {
	t.Helper()
	cmd := exec.Command("pg_dump", "-Fc", "-h", host, "-U", "postgres", db)
	cmd.Env = append(os.Environ(), "PGPASSWORD="+os.Getenv("BB_IT_PG_PASSWORD"), "PGSSLMODE=disable")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func makePGSource(t *testing.T, host string, rows int) string {
	t.Helper()
	db := "src_" + randHex(4)
	psql(t, host, "postgres", "create database "+db)
	psql(t, host, db, fmt.Sprintf(`create extension if not exists vector;
create table docs (id serial primary key, body text not null, emb vector(3), created timestamptz default '2026-01-01');
insert into docs (body, emb) select 'document '||i||' '||md5(i::text), ('['||i||','||(i*2)||','||(i*3)||']')::vector from generate_series(1,%d) i;
create table "Mixed Case" (k text primary key, v jsonb);
insert into "Mixed Case" values ('a', '{"x":1}'), ('b', '{"y":[1,2]}');
create schema extra; create table extra.t (n numeric(20,5)); insert into extra.t values (1.5), (123456789.12345);`, rows))
	psql(t, host, db, `do $$ begin if not exists (select from pg_roles where rolname = 'appuser') then create role appuser login password 'appuser-pass-1'; end if; end $$; grant connect on database `+db+` to appuser; grant select on docs to appuser;`)
	return db
}

func TestEndToEnd(t *testing.T) {
	need(t, "BB_IT_S3", "BB_IT_PG", "BB_IT_MARIADB")
	e := newEnv(t)
	servers := pgServers(t)
	pg := servers[len(servers)-1]

	// A database dumped directly (Managed-style, credentials from a mounted secret).
	direct := makePGSource(t, pg.host, 2000)
	dbItem := contract.Item{ID: ulid(), Kind: "database", Name: "app-db", Region: "fr-par", ExternalID: "inst-" + randHex(4),
		Engine: "postgresql", Method: "dump", Database: direct, Credentials: "secret"}
	dbPassword := os.Getenv("BB_IT_PG_PASSWORD")
	e.dbSecret(dbItem.ID, map[string]any{"user": "postgres", "password": dbPassword, "host": pg.host, "port": 5432, "sslmode": "disable"})

	// A Serverless SQL database through the native export (fake API serves a pg_dump -Fc).
	native := makePGSource(t, pg.host, 500)
	sdbItem := contract.Item{ID: ulid(), Kind: "serverless_database", Name: "app-serverless", Region: "fr-par",
		ExternalID: "cdfa5f33-a29f-457f-bf7b-" + randHex(6), Engine: "postgresql", Method: "native_export", Database: native, Credentials: "iam"}
	backupID := "bk-" + randHex(6)
	e.api.files[backupID] = pgDumpCustom(t, pg.host, native)
	e.api.backups[sdbItem.ExternalID] = []map[string]any{{"id": backupID, "status": "ready", "created_at": time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339), "database_id": sdbItem.ExternalID}}

	// MariaDB.
	mdb := "m_" + randHex(4)
	mariadb(t, "", "create database "+mdb)
	mariadb(t, mdb, "create table t (id int primary key, s varchar(50), b blob); insert into t values (1,'een',x'00ff'),(2,'twee',null); create view v as select id from t;")
	myItem := contract.Item{ID: ulid(), Kind: "database", Name: "app-mysql", Region: "fr-par", ExternalID: "inst-" + randHex(4),
		Engine: "mysql", Method: "dump", Database: mdb, Credentials: "secret"}
	e.dbSecret(myItem.ID, map[string]any{"user": "root", "password": os.Getenv("BB_IT_MARIADB_PASSWORD"), "host": os.Getenv("BB_IT_MARIADB"), "port": 3306})

	// A bucket with metadata and things to exclude.
	src := "src-" + randHex(4)
	bucket(t, src, "", 0)
	c := admin(t)
	ctx := context.Background()
	objects := map[string]http.Header{
		"index.html":         {"Content-Type": {"text/html; charset=utf-8"}, "Cache-Control": {"max-age=60"}, "X-Amz-Meta-Owner": {"jasper"}},
		"img/logo.png":       {"Content-Type": {"image/png"}, "Content-Disposition": {`inline; filename="logo.png"`}},
		"img/deep/a b ü.txt": {"Content-Type": {"text/plain"}, "X-Amz-Meta-Some_key": {"with underscore"}},
		"docs/report.pdf":    {"Content-Type": {"application/pdf"}, "Content-Encoding": {"identity"}},
		"cache/skip.bin":     {"Content-Type": {"application/octet-stream"}},
		"tmp/x.tmp":          {"Content-Type": {"text/plain"}},
	}
	for k, h := range objects {
		if _, err := c.Put(ctx, src, k, []byte("content of "+k+strings.Repeat("!", len(k)*100)), &s3.PutOptions{Headers: h}); err != nil {
			t.Fatal(err)
		}
	}
	bItem := contract.Item{ID: ulid(), Kind: "bucket", Name: src, Region: "fr-par", Exclude: []string{"cache/", "*.tmp"}, Shard: "none"}

	e.plan.Items = []contract.Item{bItem, dbItem, sdbItem, myItem} // the runner orders databases first
	e.plan.Excluded = []contract.Skipped{{ID: ulid(), Kind: "bucket", Name: e.state, Reason: "state"}}
	primary := e.destination("primary", "governance", 1)
	secondary := e.destination("secondary", "", 0)

	// First run: no runner key yet, an empty secret waits in Secret Manager.
	keySecret := e.api.secret("brewless-backup-app-production", nil)
	dotenvValue := "dotenv-" + randHex(8)
	dotenvID := e.api.secret("app-production-env", []byte("APP_KEY=base64:"+dotenvValue+"\nDB_PASSWORD="+dbPassword+"\n"))
	e.writePlan()
	e.writeEnvSnapshot(dotenvID, 1)

	// Without the secret's id the runner does not search for it.
	r := e.run("backup")
	if fin := e.hook.find("run.finished"); r.code != 3 || len(fin) != 1 ||
		fin[0]["data"].(map[string]any)["error"].(map[string]any)["code"] != contract.ErrSecretMissing ||
		!strings.Contains(fin[0]["data"].(map[string]any)["error"].(map[string]any)["message"].(string), "BB_RUNNER_KEY_SECRET_ID") {
		t.Fatalf("backup without BB_RUNNER_KEY_SECRET_ID: exit %d\n%s", r.code, r.stdout)
	}
	e.hook.reset()
	e.vars["BB_RUNNER_KEY_SECRET_ID"] = keySecret

	r = e.run("backup")
	t.Logf("first backup: exit %d in %s", r.code, r.dur)
	if r.code != 0 {
		t.Fatalf("backup exit %d:\n%s", r.code, r.stdout)
	}
	e.password = string(e.api.latest(keySecret))
	if len(e.password) < 40 {
		t.Fatalf("runner key not stored in Secret Manager: %q", e.password)
	}
	for _, s := range []string{e.password, dotenvValue, dbPassword, os.Getenv("BB_IT_MARIADB_PASSWORD"), os.Getenv("BB_IT_S3_SECRET"), e.hook.secret, "X-Amz-Signature=presigned"} {
		if strings.Contains(r.stdout, s) || strings.Contains(e.hook.all(), s) {
			t.Errorf("a secret reached the log or a report: %q", s)
		}
	}

	fin := e.hook.find("run.finished")
	if len(fin) != 1 {
		t.Fatalf("run.finished reports: %d", len(fin))
	}
	data := fin[0]["data"].(map[string]any)
	if data["status"] != "successful" {
		t.Fatalf("status %v: %s", data["status"], e.hook.all())
	}
	items := data["items"].([]any)
	if len(items) != 5 {
		t.Fatalf("items: %d", len(items))
	}
	if items[0].(map[string]any)["kind"] == "bucket" {
		t.Fatal("databases are not first")
	}
	for _, it := range items {
		m := it.(map[string]any)
		ids := m["snapshot_ids"].(map[string]any)
		if ids[primary.ID] == nil || ids[secondary.ID] == nil {
			t.Errorf("%v lacks snapshot ids on both destinations: %v", m["name"], ids)
		}
	}
	for _, d := range data["destinations"].([]any) {
		m := d.(map[string]any)
		if m["status"] != "successful" || m["checked"] != true {
			t.Errorf("destination %v", m)
		}
	}
	st := e.status()
	if st.Last.Status != "successful" || !st.Last.Reported || st.LastSuccessAt == nil || len(st.Destinations) != 2 || st.Running != nil {
		t.Fatalf("status: %+v", st)
	}
	runFile := e.stateJSON("runs/"+st.Last.RunID+".json", nil)
	if err := schematest.Validate("report", runFile); err != nil {
		t.Fatal(err)
	}

	// Layout of the repository.
	for _, want := range [][]string{
		{"item:" + dbItem.ID, "part:data"}, {"item:" + dbItem.ID, "part:meta"}, {"item:" + sdbItem.ID, "part:data"},
		{"item:" + myItem.ID, "part:meta"}, {"item:" + bItem.ID, "kind:bucket"}, {"item:" + e.id, "kind:config"},
	} {
		s := e.snapshots(primary, want...)
		if len(s) != 1 || s[0]["hostname"] != "brewless-backup" {
			t.Errorf("snapshots %v: %d", want, len(s))
		}
	}
	ls, _ := e.restic(primary, e.password, "ls", "--tag", "kind:bucket", "latest")
	for _, want := range []string{"/buckets/" + src + "/index.html", "/buckets/" + src + "/img/deep/a b ü.txt", "/manifest/" + src + ".jsonl"} {
		if !bytes.Contains(ls, []byte(want)) {
			t.Errorf("bucket snapshot lacks %s:\n%s", want, ls)
		}
	}
	for _, unwanted := range []string{"cache/skip.bin", "x.tmp"} {
		if bytes.Contains(ls, []byte(unwanted)) {
			t.Errorf("excluded %s is in the snapshot", unwanted)
		}
	}
	dotenv, _ := e.restic(primary, e.password, "dump", "--tag", "kind:config", "latest", "/config/env.dotenv")
	if !bytes.Contains(dotenv, []byte(dotenvValue)) {
		t.Error("the dotenv is not in the configuration snapshot")
	}
	// The Recovery Kit is in the state bucket too, both files.
	for _, k := range []string{"kit/recovery.json", "kit/RECOVERY.md"} {
		if b, _, err := admin(t).GetBytes(ctx, e.state, e.id+"/"+k); err != nil || len(b) == 0 {
			t.Errorf("state bucket %s: %v", k, err)
		}
	}
	meta, _ := e.restic(primary, e.password, "dump", "--tag", "item:"+dbItem.ID+",part:meta", "latest", "/db/app-db.meta.json")
	var m map[string]any
	json.Unmarshal(meta, &m)
	if m["engine"] != "postgresql" || !strings.Contains(string(meta), `"vector"`) || !strings.Contains(string(meta), `"appuser"`) || strings.Contains(string(meta), "appuser-pass") {
		t.Errorf("meta.json: %s", meta)
	}
	nmeta, _ := e.restic(primary, e.password, "dump", "--tag", "item:"+sdbItem.ID+",part:meta", "latest", "/db/app-serverless.meta.json")
	if !strings.Contains(string(nmeta), backupID) || !strings.Contains(string(nmeta), `"native_export"`) {
		t.Errorf("native meta.json: %s", nmeta)
	}
	sqlPlain, _ := e.restic(primary, e.password, "dump", "--tag", "item:"+sdbItem.ID+",part:data", "latest", "/db/app-serverless.sql")
	if !bytes.Contains(sqlPlain, []byte("CREATE TABLE public.docs")) {
		t.Error("the native export was not converted to plain SQL")
	}

	// The Recovery Kit on both destinations.
	for _, d := range []contract.Destination{primary, secondary} {
		raw, _, err := c.GetBytes(ctx, d.Bucket, "recovery.json")
		if err != nil {
			t.Fatalf("recovery.json on %s: %v", d.ID, err)
		}
		if err := schematest.Validate("recovery", raw); err != nil {
			t.Fatalf("recovery.json: %v", err)
		}
		md, _, err := c.GetBytes(ctx, d.Bucket, "RECOVERY.md")
		if err != nil || !bytes.Contains(md, []byte(d.Bucket)) || bytes.Contains(md, []byte(e.password)) {
			t.Fatalf("RECOVERY.md on %s: %v", d.ID, err)
		}
	}
	if fin[0]["data"].(map[string]any)["kit_hash"] == nil {
		t.Error("no kit_hash")
	}

	// A second run is incremental: the bucket is only listed.
	e.vars["BB_REPOSITORY_PASSWORD"] = e.password
	r = e.run("backup", "--trigger", "manual")
	if r.code != 0 {
		t.Fatalf("second backup exit %d:\n%s", r.code, r.stdout)
	}
	fin = e.hook.find("run.finished")
	for _, it := range fin[1]["data"].(map[string]any)["items"].([]any) {
		m := it.(map[string]any)
		if m["kind"] == "bucket" && m["bytes_added"].(float64) > 20000 {
			t.Errorf("unchanged bucket added %v bytes", m["bytes_added"])
		}
	}

	// Restore the database into a new database (T1 for this version).
	target := "restored_" + randHex(4)
	psql(t, pg.host, "postgres", "create database "+target)
	targetID := ulid()
	e.dbSecret(targetID, map[string]any{"user": "postgres", "password": dbPassword, "host": pg.host, "port": 5432, "sslmode": "disable"})
	runID := st.Last.RunID
	reqID := e.request("restore", map[string]any{"restore": map[string]any{
		"point": "run:" + runID, "destination": primary.ID, "item": dbItem.ID, "paths": []string{},
		"target":    map[string]any{"id": targetID, "kind": "managed_database", "name": target, "external_id": "inst-new", "credentials": "secret", "database": target},
		"overwrite": false}})
	r = e.run("run", "restore", "--request", reqID)
	if r.code != 0 {
		t.Fatalf("restore exit %d:\n%s", r.code, r.stdout)
	}
	if got, want := pgChecksum(t, pg.host, target), pgChecksum(t, pg.host, direct); got != want {
		t.Fatalf("restored database differs:\n%s\n%s", got, want)
	}
	if psql(t, pg.host, target, "select count(*) from pg_extension where extname='vector'") != "1" {
		t.Error("pgvector missing after restore")
	}
	if rf := e.hook.find("restore.finished"); len(rf) != 1 || rf[0]["data"].(map[string]any)["status"] != "successful" {
		t.Fatalf("restore.finished: %v", rf)
	}

	// Restore the bucket into a new bucket: objects and metadata (T8).
	restored := "restored-" + randHex(4)
	bucket(t, restored, "", 0)
	reqID = e.request("restore", map[string]any{"restore": map[string]any{
		"point": "run:" + runID, "destination": secondary.ID, "item": bItem.ID, "paths": []string{},
		"target": map[string]any{"id": ulid(), "kind": "bucket", "name": restored, "region": "fr-par"}, "overwrite": false}})
	r = e.run("run", "restore", "--request", reqID)
	if r.code != 0 {
		t.Fatalf("bucket restore exit %d:\n%s", r.code, r.stdout)
	}
	for k, h := range objects {
		got, _, err := c.GetBytes(ctx, restored, k)
		excluded := strings.HasPrefix(k, "cache/") || strings.HasSuffix(k, ".tmp")
		if excluded {
			if err == nil {
				t.Errorf("excluded %s was restored", k)
			}
			continue
		}
		if err != nil || string(got) != "content of "+k+strings.Repeat("!", len(k)*100) {
			t.Errorf("%s: %v", k, err)
			continue
		}
		hh, _ := c.Head(ctx, restored, k)
		for name := range h {
			if hh.Get(name) != h.Get(name) {
				t.Errorf("%s: %s is %q, want %q", k, name, hh.Get(name), h.Get(name))
			}
		}
	}

	// A restore that would write outside its prefix is refused before it
	// writes anything: exit 4, run.refused invalid_request, request gone.
	for _, bad := range []map[string]any{
		{"paths": []string{}, "prefix": "restore-x/../"},
		{"paths": []string{"docs/../../etc"}, "prefix": "restore-y/"},
	} {
		before := 0
		c.List(ctx, restored, "", func(s3.ListItem) error { before++; return nil })
		tgt := map[string]any{"id": ulid(), "kind": "bucket", "name": restored, "region": "fr-par", "prefix": bad["prefix"]}
		reqID = e.request("restore", map[string]any{"restore": map[string]any{
			"point": "run:" + runID, "destination": secondary.ID, "item": bItem.ID, "paths": bad["paths"],
			"target": tgt, "overwrite": false}})
		if r = e.run("run", "restore", "--request", reqID); r.code != 4 {
			t.Fatalf("restore with %v: exit %d, want 4\n%s", bad, r.code, r.stdout)
		}
		ref := e.hook.find("run.refused")
		if d := ref[len(ref)-1]["data"].(map[string]any); d["reason"] != "invalid_request" || d["request"] != reqID {
			t.Fatalf("run.refused: %v", d)
		}
		after := 0
		c.List(ctx, restored, "", func(s3.ListItem) error { after++; return nil })
		if after != before {
			t.Fatalf("a refused restore wrote %d objects", after-before)
		}
		if _, _, err := admin(t).GetBytes(ctx, e.state, e.id+"/requests/"+reqID+".json"); err == nil {
			t.Fatal("the refused request file stays")
		}
	}

	// A database download into the customer's bucket (dump request).
	reqID = e.request("dump", map[string]any{"dump": map[string]any{
		"point": "run:" + runID, "destination": primary.ID, "item": myItem.ID, "path": "db/app-mysql.sql",
		"upload": map[string]any{"bucket": e.state, "key": e.id + "/downloads/app-mysql.sql.zst", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}}})
	r = e.run("run", "dump", "--request", reqID)
	if r.code != 0 {
		t.Fatalf("dump exit %d:\n%s", r.code, r.stdout)
	}
	zst, _, err := c.GetBytes(ctx, e.state, e.id+"/downloads/app-mysql.sql.zst")
	if err != nil || len(zst) < 100 || !bytes.HasPrefix(zst, []byte{0x28, 0xb5, 0x2f, 0xfd}) {
		t.Fatalf("download: %v (%d bytes)", err, len(zst))
	}

	// A variables restore (T-C4). The secret moved on since the backup
	// (revision 2). First the key-name diff against the newest revision; then
	// an apply against a stale revision, refused; then the apply of two
	// chosen names. No value reaches a report or the log.
	newValue := "now-" + randHex(8)
	e.api.mu.Lock()
	e.api.secrets[dotenvID] = append(e.api.secrets[dotenvID], []byte("APP_KEY=base64:"+newValue+"\nADDED_LATER=x-"+newValue+"\n"))
	e.api.mu.Unlock()
	varTarget := map[string]any{"id": ulid(), "kind": "environment_variables", "name": "app/production", "external_id": dotenvID}
	variablesRun := func(extra map[string]any, wantCode int) map[string]any {
		t.Helper()
		body := map[string]any{"point": "run:" + runID, "destination": primary.ID, "item": e.id, "paths": []string{}, "target": varTarget, "overwrite": false}
		for k, v := range extra {
			body[k] = v
		}
		reqID := e.request("restore", map[string]any{"restore": body})
		r := e.run("run", "restore", "--request", reqID)
		if r.code != wantCode {
			t.Fatalf("variables restore %v: exit %d, want %d\n%s", extra, r.code, wantCode, r.stdout)
		}
		for _, v := range []string{dotenvValue, newValue, dbPassword} {
			if strings.Contains(r.stdout, v) || strings.Contains(e.hook.all(), v) {
				t.Fatalf("a variable value reached the log or a report (%v)", extra)
			}
		}
		rfs := e.hook.find("restore.finished")
		return rfs[len(rfs)-1]["data"].(map[string]any)
	}
	d := variablesRun(map[string]any{"apply": false}, 0)
	got, _ := json.Marshal(d["variables"])
	if want := `{"added":["DB_PASSWORD"],"applied":false,"changed":["APP_KEY"],"removed":["ADDED_LATER"],"revision":2}`; string(got) != want {
		t.Fatalf("compare: %s, want %s", got, want)
	}
	d = variablesRun(map[string]any{"apply": true, "names": []string{"APP_KEY"}, "revision": 1}, 3)
	if d["error"].(map[string]any)["code"] != "stale" || len(e.api.secrets[dotenvID]) != 2 {
		t.Fatalf("a stale apply: %v, %d revisions", d["error"], len(e.api.secrets[dotenvID]))
	}
	d = variablesRun(map[string]any{"apply": true, "names": []string{"APP_KEY", "DB_PASSWORD"}, "revision": 2}, 0)
	v := d["variables"].(map[string]any)
	written := e.api.latest(dotenvID)
	sum := sha256.Sum256(written)
	if v["applied"] != true || v["revision"] != float64(3) || v["checksum"] != hex.EncodeToString(sum[:]) || fmt.Sprint(v["keys"]) != "[ADDED_LATER APP_KEY DB_PASSWORD]" {
		t.Fatalf("apply: %v", v)
	}
	if want := "APP_KEY=base64:" + dotenvValue + "\nADDED_LATER=x-" + newValue + "\nDB_PASSWORD=" + dbPassword + "\n"; string(written) != want {
		t.Fatal("the new revision is not today's dotenv with the two chosen names from the snapshot")
	}

	// The capability test.
	reqID = e.request("test-destination", map[string]any{"test_destination": map[string]any{"destination": primary.ID}})
	r = e.run("run", "test-destination", "--request", reqID)
	dt := e.hook.find("destination.tested")
	if r.code != 0 || len(dt) != 1 {
		t.Fatalf("test-destination exit %d: %v\n%s", r.code, dt, r.stdout)
	}
	caps := dt[0]["data"].(map[string]any)["capabilities"].(map[string]any)
	if caps["versioning"] != true || caps["object_lock"] != true || caps["lock_mode"] != "governance" || caps["multipart"] != true || caps["put"] != true {
		t.Errorf("capabilities: %v", caps)
	}

	// The recovery key: handover, then a restore with only the kit and that key (T20, T19).
	priv, pub, _ := keys.NewKeyPair()
	reqID = e.request("recovery-key", map[string]any{"recovery_key": map[string]any{"public_key": pub, "replaces": []string{}}})
	r = e.run("run", "recovery-key", "--request", reqID)
	ho := e.hook.find("key.handover")
	if r.code != 0 || len(ho) != 1 {
		t.Fatalf("recovery-key exit %d:\n%s", r.code, r.stdout)
	}
	hd := ho[0]["data"].(map[string]any)
	recoveryKey, err := keys.Decrypt(priv, hd["ciphertext"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.stdout, recoveryKey) || strings.Contains(string(e.stateJSON("status.json", nil)), recoveryKey) {
		t.Fatal("the recovery key reached the log or the state bucket")
	}
	keyIDs := hd["key_ids"].(map[string]any)
	if len(keyIDs) != 2 {
		t.Fatalf("key ids: %v", keyIDs)
	}

	kitDir := t.TempDir()
	kitRaw, _, _ := c.GetBytes(ctx, secondary.Bucket, "recovery.json")
	os.WriteFile(filepath.Join(kitDir, "recovery.json"), kitRaw, 0o600)
	recover := func(args ...string) (string, error) {
		cmd := exec.Command(binary(t), append([]string{"recover", "--kit", filepath.Join(kitDir, "recovery.json"), "--destination", secondary.ID}, args...)...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + kitDir, "AWS_ACCESS_KEY_ID=" + os.Getenv("BB_IT_S3_ACCESS"),
			"AWS_SECRET_ACCESS_KEY=" + os.Getenv("BB_IT_S3_SECRET"), "RESTIC_PASSWORD=" + recoveryKey}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := recover("snapshots"); err != nil || !strings.Contains(out, "run:"+runID) {
		t.Fatalf("recover snapshots: %v\n%s", err, out)
	}
	sqlFile := filepath.Join(kitDir, "db.sql")
	if out, err := recover("database", "app-db", "--point", "run:"+runID, "--output", sqlFile); err != nil {
		t.Fatalf("recover database: %v\n%s", err, out)
	}
	fresh := "fromkit_" + randHex(4)
	psql(t, pg.host, "postgres", "create database "+fresh)
	load := exec.Command("psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-h", pg.host, "-U", "postgres", "-d", fresh, "-f", sqlFile)
	load.Env = append(os.Environ(), "PGPASSWORD="+dbPassword, "PGSSLMODE=disable")
	if out, err := load.CombinedOutput(); err != nil {
		t.Fatalf("loading the kit's dump: %v\n%s", err, out)
	}
	if pgChecksum(t, pg.host, fresh) != pgChecksum(t, pg.host, direct) {
		t.Fatal("database from the kit differs")
	}
	cfgDir := filepath.Join(kitDir, "cfg")
	if out, err := recover("config", "--target-dir", cfgDir); err != nil {
		t.Fatalf("recover config: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(cfgDir, "config", "env.dotenv")); !bytes.Contains(b, []byte(dotenvValue)) {
		t.Fatal("dotenv not recovered")
	}
	bucketDir := filepath.Join(kitDir, "b")
	if out, err := recover("bucket", src, "--target-dir", bucketDir); err != nil {
		t.Fatalf("recover bucket: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(bucketDir, "buckets", src, "img", "logo.png")); err != nil {
		t.Fatal("bucket not recovered to a directory")
	}

	// remove-key: the recovery key stops working; the runner's own key is refused.
	removeIDs := map[string]any{}
	for k, v := range keyIDs {
		removeIDs[k] = v
	}
	reqID = e.request("remove-key", map[string]any{"remove_key": map[string]any{"key_ids": removeIDs}})
	if r = e.run("maintain", "--request", reqID); r.code != 0 {
		t.Fatalf("remove-key exit %d:\n%s", r.code, r.stdout)
	}
	if _, err := recover("snapshots"); err == nil {
		t.Fatal("the removed recovery key still opens the repository")
	}
	own, _ := e.restic(primary, e.password, "key", "list", "--json")
	var ks []map[string]any
	json.Unmarshal(own, &ks)
	var current string
	for _, k := range ks {
		if k["current"] == true {
			current = k["id"].(string)
		}
	}
	reqID = e.request("remove-key", map[string]any{"remove_key": map[string]any{"key_ids": map[string]string{primary.ID: current}}})
	if r = e.run("maintain", "--request", reqID); r.code == 0 {
		t.Fatal("the runner removed its own key")
	}
	if _, err := e.restic(primary, e.password, "snapshots"); err != nil {
		t.Fatal("the runner key no longer works")
	}
}
