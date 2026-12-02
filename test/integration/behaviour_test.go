//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/s3"
)

// dbEnv is an environment with one direct-dump PostgreSQL item.
func dbEnv(t *testing.T, host string, rows int) (*env, contract.Item, string) {
	e := newEnv(t)
	src := makePGSource(t, host, rows)
	it := contract.Item{ID: ulid(), Kind: "database", Name: "db", Region: "fr-par", ExternalID: "inst", Engine: "postgresql", Method: "dump", Database: src, Credentials: "secret"}
	e.dbSecret(it.ID, map[string]any{"user": "postgres", "password": os.Getenv("BB_IT_PG_PASSWORD"), "host": host, "port": 5432, "sslmode": "disable"})
	e.plan.Items = []contract.Item{it}
	e.plan.Secrets = false
	e.password = "runner-key-" + randHex(16)
	e.vars["BB_REPOSITORY_PASSWORD"] = e.password
	e.vars["BB_DEV_WEBHOOK_DELAYS"] = "100ms,100ms"
	e.writeEnvSnapshot("", 1)
	return e, it, src
}

// T1 on every supported version: a direct dump and a native export restore
// to identical tables, with pgvector.
func TestPostgresVersions(t *testing.T) {
	for _, pg := range pgServers(t) {
		t.Run("pg"+pg.version, func(t *testing.T) {
			e, it, src := dbEnv(t, pg.host, 300)
			native := makePGSource(t, pg.host, 200)
			n := contract.Item{ID: ulid(), Kind: "serverless_database", Name: "sdb", Region: "fr-par", ExternalID: "sdb-" + randHex(4), Engine: "postgresql", Method: "native_export", Database: native, Credentials: "iam"}
			e.api.files["b1"] = pgDumpCustom(t, pg.host, native)
			e.api.backups[n.ExternalID] = []map[string]any{{"id": "b1", "status": "ready", "created_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), "database_id": n.ExternalID}}
			e.plan.Items = append(e.plan.Items, n)
			p := e.destination("primary", "", 0)
			e.writePlan()
			if r := e.run("backup"); r.code != 0 {
				t.Fatalf("exit %d\n%s", r.code, r.stdout)
			}
			run := e.status().Last.RunID
			for _, c := range []struct {
				item contract.Item
				src  string
			}{{it, src}, {n, native}} {
				target := "t_" + randHex(4)
				psql(t, pg.host, "postgres", "create database "+target)
				tid := ulid()
				tgt := map[string]any{"id": tid, "kind": "managed_database", "name": target, "credentials": "secret", "database": target}
				if c.item.ID == n.ID {
					// credentials environment: the application's own user from
					// the newest revision of the environment's secret.
					sid := e.api.secret("app-production-env-"+randHex(3), []byte("APP_KEY=x\nDB_USERNAME=postgres\nDB_PASSWORD="+os.Getenv("BB_IT_PG_PASSWORD")+"\n"))
					tgt = map[string]any{"id": tid, "kind": "managed_database", "name": target, "credentials": "environment", "secret": sid, "host": pg.host, "port": 5432, "database": target}
					e.vars["BB_DEV_DB_SSLMODE"] = "disable"
				} else {
					e.dbSecret(tid, map[string]any{"user": "postgres", "password": os.Getenv("BB_IT_PG_PASSWORD"), "host": pg.host, "port": 5432, "sslmode": "disable"})
				}
				req := e.request("restore", map[string]any{"restore": map[string]any{"point": "run:" + run, "destination": p.ID, "item": c.item.ID, "paths": []string{},
					"target": tgt, "overwrite": false}})
				if r := e.run("run", "restore", "--request", req); r.code != 0 {
					t.Fatalf("restore of %s exit %d\n%s", c.item.Name, r.code, r.stdout)
				}
				if a, b := pgChecksum(t, pg.host, target), pgChecksum(t, pg.host, c.src); a != b {
					t.Fatalf("%s differs after restore on PostgreSQL %s", c.item.Name, pg.version)
				}
			}
			meta, _ := e.restic(p, e.password, "dump", "--tag", "item:"+it.ID+",part:meta", "latest", "/db/db.meta.json")
			var m map[string]any
			json.Unmarshal(meta, &m)
			if !strings.HasPrefix(fmt.Sprint(m["server_version"]), pg.version) {
				t.Errorf("meta server_version %v on %s", m["server_version"], pg.version)
			}
		})
	}
}

// MariaDB: dump, restore into a new database, same rows.
func TestMariaDB(t *testing.T) {
	need(t, "BB_IT_MARIADB")
	e := newEnv(t)
	e.password = "runner-key-" + randHex(16)
	e.vars["BB_REPOSITORY_PASSWORD"] = e.password
	src := "m_" + randHex(4)
	mariadb(t, "", "create database "+src)
	mariadb(t, src, "create table t (id int primary key, s varchar(50) charset utf8mb4, b blob, d datetime(3)); insert into t values (1,'één 😀',x'00ff10','2026-12-01 10:00:00.123'),(2,null,null,null); create table u (x int); insert into u select seq from seq_1_to_1000; create procedure p() select 1; create trigger tr before insert on u for each row set new.x = new.x;")
	creds := map[string]any{"user": "root", "password": os.Getenv("BB_IT_MARIADB_PASSWORD"), "host": os.Getenv("BB_IT_MARIADB"), "port": 3306}
	it := contract.Item{ID: ulid(), Kind: "database", Name: "maria", Region: "fr-par", ExternalID: "i", Engine: "mysql", Method: "dump", Database: src, Credentials: "secret"}
	e.dbSecret(it.ID, creds)
	e.plan.Items = []contract.Item{it}
	e.plan.Secrets = false
	p := e.destination("primary", "", 0)
	e.writePlan()
	e.writeEnvSnapshot("", 1)
	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.stdout)
	}
	target := "r_" + randHex(4)
	mariadb(t, "", "create database "+target)
	tid := ulid()
	e.dbSecret(tid, creds)
	req := e.request("restore", map[string]any{"restore": map[string]any{"point": "run:" + e.status().Last.RunID, "destination": p.ID, "item": it.ID, "paths": []string{},
		"target": map[string]any{"id": tid, "kind": "managed_database", "name": target, "credentials": "secret", "database": target}, "overwrite": false}})
	if r := e.run("run", "restore", "--request", req); r.code != 0 {
		t.Fatalf("restore exit %d\n%s", r.code, r.stdout)
	}
	q := "select count(*), md5(group_concat(concat_ws(',',id,hex(s),hex(b),d) order by id)) from t"
	if a, b := mariadb(t, target, q), mariadb(t, src, q); a != b {
		t.Fatalf("restored rows differ: %s vs %s", a, b)
	}
	if a := mariadb(t, target, "select count(*) from u"); a != "1000" {
		t.Fatalf("u has %s rows", a)
	}
	if mariadb(t, target, "select count(*) from information_schema.routines where routine_schema = database()") != "1" ||
		mariadb(t, target, "select count(*) from information_schema.triggers where trigger_schema = database()") != "1" {
		t.Fatal("routine or trigger missing")
	}
}

// T13: backup, forget and prune work on Object Lock buckets in both modes;
// deletes become delete markers; locked versions cannot be removed with
// the runner's key; Governance can be bypassed by an admin, Compliance not.
func TestObjectLock(t *testing.T) {
	servers := pgServers(t)
	for _, mode := range []string{"governance", "compliance"} {
		t.Run(mode, func(t *testing.T) {
			e, _, _ := dbEnv(t, servers[0].host, 200)
			e.plan.Retention = contract.Retention{Last: 3}
			p := e.destination("primary", mode, 1)
			e.writePlan()
			for i := 0; i < 5; i++ {
				if r := e.run("backup"); r.code != 0 {
					t.Fatalf("backup %d exit %d\n%s", i, r.code, r.stdout)
				}
			}
			e.pruneToday()
			if r := e.run("maintain"); r.code != 0 {
				t.Fatalf("maintain (forget + prune + check) exit %d\n%s", r.code, r.stdout)
			}
			fins := e.hook.find("run.finished")
			last := fins[len(fins)-1]["data"].(map[string]any)["destinations"].([]any)[0].(map[string]any)
			if last["forgotten"].(float64) < 2 {
				t.Errorf("forget removed %v snapshots on a locked bucket", last["forgotten"])
			}
			if n := len(e.snapshots(p, "part:data")); n != 3 {
				t.Errorf("%d data snapshots left, want --keep-last 3", n)
			}
			c := admin(t)
			ctx := context.Background()
			versions, err := c.ListVersions(ctx, p.Bucket, "repo/snapshots/")
			if err != nil {
				t.Fatal(err)
			}
			var markers, noncurrent int
			var victim s3.Version
			for _, v := range versions {
				switch {
				case v.DeleteMarker:
					markers++
				case !v.IsLatest:
					noncurrent++
					victim = v
				}
			}
			if markers == 0 || noncurrent == 0 {
				t.Fatalf("expected delete markers and kept versions, got %d markers, %d noncurrent", markers, noncurrent)
			}
			if err := c.DeleteVersion(ctx, p.Bucket, victim.Key, victim.VersionID, false); err == nil {
				t.Fatal("a locked version was deleted without bypass")
			}
			err = c.DeleteVersion(ctx, p.Bucket, victim.Key, victim.VersionID, true)
			if mode == "compliance" && err == nil {
				t.Fatal("compliance mode allowed a bypass delete")
			}
			if mode == "governance" && err != nil {
				t.Fatalf("governance mode refused the admin's bypass: %v", err)
			}
			// The repository still opens and checks after all of it.
			if _, err := e.restic(p, e.password, "check"); err != nil {
				t.Fatalf("restic check: %v", err)
			}
			measurement(t, map[string]any{"test": "T13", "mode": mode, "delete_markers": markers, "noncurrent_versions": noncurrent})
		})
	}
}

// T14: a run killed halfway leaves no snapshot; status.json still names
// it; the next run after the stale period takes over, records it as
// abandoned, removes the dead run's lock and succeeds. The dead run runs on
// another host (its own UTS namespace, hostname dead-run-host), as a real
// job does: restic counts that host's fresh lock stale only after 30
// minutes, so only the takeover's `unlock --remove-all` lets check through.
func TestInterruptedRun(t *testing.T) {
	servers := pgServers(t)
	e, it, _ := dbEnv(t, servers[len(servers)-1].host, 1500000)
	p := e.destination("primary", "", 0)
	e.writePlan()
	ctx := context.Background()
	locks := func() []string {
		var keys []string
		admin(t).List(ctx, p.Bucket, "repo/locks/", func(it s3.ListItem) error {
			keys = append(keys, it.Key)
			return nil
		})
		return keys
	}

	cmd := exec.Command("unshare", "--uts", "--", "sh", "-c", `hostname dead-run-host && exec "$0" backup`, binary(t))
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + e.work, "TMPDIR=" + e.work}
	for k, v := range e.vars {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Kill the whole process group (runner, restic, pg_dump) while pg_dump
	// streams and restic holds its lock.
	deadline := time.Now().Add(2 * time.Minute)
	for (!processRunning("pg_dump") || len(locks()) == 0) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	cmd.Wait()
	if len(locks()) == 0 {
		t.Fatalf("the killed run left no restic lock; the takeover would prove nothing\n%s", out.String())
	}
	if l, _ := e.restic(p, e.password, "list", "locks", "--no-lock"); len(bytes.TrimSpace(l)) > 0 {
		id := strings.Fields(string(l))[0]
		if b, _ := e.restic(p, e.password, "cat", "lock", id, "--no-lock"); !bytes.Contains(b, []byte("dead-run-host")) {
			t.Fatalf("the dead run's lock is not from another host: %s", b)
		}
	}

	if n := len(e.snapshots(p, "item:"+it.ID, "part:data")); n != 0 {
		t.Fatalf("the killed run left %d snapshots", n)
	}
	st := e.status()
	if st.Running == nil {
		t.Fatal("status.json lost the running run")
	}
	dead := st.Running.RunID

	// Within 10 minutes of its heartbeat the guard refuses (exit 4).
	if r := e.run("backup"); r.code != 4 {
		t.Fatalf("overlap guard: exit %d\n%s", r.code, r.stdout)
	}
	if ref := e.hook.find("run.refused"); len(ref) != 1 || ref[0]["data"].(map[string]any)["running_run_id"] != dead {
		t.Fatalf("run.refused: %v", ref)
	}
	// Age the heartbeat past 10 minutes, as a dead run's would.
	st.Running.HeartbeatAt = time.Now().Add(-11 * time.Minute).UTC()
	b, _ := json.Marshal(st)
	admin(t).Put(context.Background(), e.state, e.id+"/status.json", b, nil)

	r := e.run("backup")
	if r.code != 0 {
		t.Fatalf("takeover run exit %d\n%s", r.code, r.stdout)
	}
	var abandoned bool
	for _, f := range e.hook.find("run.finished") {
		if f["run_id"] == dead {
			abandoned = f["data"].(map[string]any)["error"].(map[string]any)["code"] == "abandoned"
		}
	}
	if !abandoned {
		t.Fatal("the dead run was not reported as abandoned")
	}
	if left := locks(); len(left) != 0 {
		t.Fatalf("a lock was left: %v", left)
	}
	if n := len(e.snapshots(p, "item:"+it.ID, "part:data")); n != 1 {
		t.Fatalf("%d snapshots after the takeover", n)
	}
}

// T15/T16: an unreachable source fails its item (partial); a destination
// whose key was revoked fails clearly and the primary keeps its data.
func TestFailures(t *testing.T) {
	servers := pgServers(t)
	e, it, _ := dbEnv(t, servers[0].host, 100)
	broken := contract.Item{ID: ulid(), Kind: "database", Name: "gone", Region: "fr-par", ExternalID: "x", Engine: "postgresql", Method: "dump", Database: "nope", Credentials: "secret"}
	e.dbSecret(broken.ID, map[string]any{"user": "postgres", "password": "x", "host": "no-such-host.invalid", "port": 5432, "sslmode": "disable"})
	missing := contract.Item{ID: ulid(), Kind: "database", Name: "nosecret", Region: "fr-par", ExternalID: "y", Engine: "postgresql", Method: "dump", Database: "x", Credentials: "secret"}
	e.plan.Items = append(e.plan.Items, broken, missing)
	p := e.destination("primary", "", 0)
	s := e.destination("secondary", "", 0)
	e.vars["BB_DEST_"+strings.ToUpper(s.ID)+"_SECRET_KEY"] = "revoked-" + randHex(8)
	e.writePlan()
	r := e.run("backup")
	if r.code != 2 {
		t.Fatalf("exit %d, want 2 (partial)\n%s", r.code, r.stdout)
	}
	finished := e.hook.find("run.finished")
	if len(finished) == 0 {
		t.Fatalf("no run.finished delivered\n%s", r.stdout)
	}
	data := finished[0]["data"].(map[string]any)
	codes := map[string]string{}
	for _, x := range data["items"].([]any) {
		m := x.(map[string]any)
		if m["error"] != nil {
			codes[m["name"].(string)] = m["error"].(map[string]any)["code"].(string)
		}
	}
	if codes["gone"] != "source_unreachable" || codes["nosecret"] != "secret_missing" || codes["db"] != "" {
		t.Errorf("item errors: %v", codes)
	}
	for _, x := range data["destinations"].([]any) {
		m := x.(map[string]any)
		if m["id"] == s.ID && (m["status"] != "skipped" && m["status"] != "failed") {
			t.Errorf("secondary with a revoked key: %v", m)
		}
		if m["id"] == p.ID && (m["forgotten"].(float64) != 0) {
			t.Error("forget ran after a failed item")
		}
	}
	if n := len(e.snapshots(p, "item:"+it.ID)); n != 2 {
		t.Errorf("the good item has %d snapshots on the primary", n)
	}
	// With every item fine the revoked secondary is the only failure.
	e.plan.Items = e.plan.Items[:1]
	e.writePlan()
	r = e.run("backup")
	fins := e.hook.find("run.finished")
	d := fins[len(fins)-1]["data"].(map[string]any)
	var sec map[string]any
	for _, x := range d["destinations"].([]any) {
		if m := x.(map[string]any); m["id"] == s.ID {
			sec = m
		}
	}
	if r.code != 2 || sec["status"] != "failed" || sec["error"].(map[string]any)["code"] != "destination_denied" {
		t.Fatalf("exit %d, secondary %v\n%s", r.code, sec, r.stdout)
	}
}

// T18 and T22: a corrupted pack is found by check; the secondary still restores.
func TestCorruptPackAndSecondaryRestore(t *testing.T) {
	servers := pgServers(t)
	pg := servers[len(servers)-1]
	e, it, src := dbEnv(t, pg.host, 2000)
	e.plan.Limits.FullCheckDay = time.Now().In(mustLoc("Europe/Amsterdam")).Day() // maintain reads all data today
	if e.plan.Limits.FullCheckDay > 28 {
		e.plan.Limits.FullCheckDay = 28
	}
	p := e.destination("primary", "", 0)
	s := e.destination("secondary", "", 0)
	e.writePlan()
	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.stdout)
	}
	c := admin(t)
	ctx := context.Background()
	var pack string
	c.List(ctx, p.Bucket, "repo/data/", func(li s3.ListItem) error {
		if pack == "" || li.Size > 1000 {
			pack = li.Key
		}
		return nil
	})
	body, _, _ := c.GetBytes(ctx, p.Bucket, pack)
	for i := 100; i < len(body) && i < 400; i++ {
		body[i] ^= 0xff
	}
	c.Put(ctx, p.Bucket, pack, body, nil)
	if time.Now().In(mustLoc("Europe/Amsterdam")).Day() <= 28 {
		if r := e.run("maintain"); r.code == 0 {
			t.Fatal("maintain did not find the corrupted pack")
		}
		fins := e.hook.find("run.finished")
		last := fins[len(fins)-1]["data"].(map[string]any)
		if !strings.Contains(fmt.Sprint(last["destinations"]), "check_failed") {
			t.Errorf("no check_failed: %v", last["destinations"])
		}
	}
	// Restore from the secondary.
	target := "fromsec_" + randHex(4)
	psql(t, pg.host, "postgres", "create database "+target)
	tid := ulid()
	e.dbSecret(tid, map[string]any{"user": "postgres", "password": os.Getenv("BB_IT_PG_PASSWORD"), "host": pg.host, "port": 5432, "sslmode": "disable"})
	run := e.hook.find("run.finished")[0]["run_id"].(string)
	req := e.request("restore", map[string]any{"restore": map[string]any{"point": "run:" + run, "destination": s.ID, "item": it.ID, "paths": []string{},
		"target": map[string]any{"id": tid, "kind": "managed_database", "name": target, "credentials": "secret", "database": target}, "overwrite": false}})
	if r := e.run("run", "restore", "--request", req); r.code != 0 {
		t.Fatalf("restore from the secondary exit %d\n%s", r.code, r.stdout)
	}
	if pgChecksum(t, pg.host, target) != pgChecksum(t, pg.host, src) {
		t.Fatal("restore from the secondary differs")
	}
}

// processRunning looks for a process by its command name in /proc.
func processRunning(name string) bool {
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		b, err := os.ReadFile("/proc/" + e.Name() + "/comm")
		if err == nil && strings.TrimSpace(string(b)) == name {
			return true
		}
	}
	return false
}

func mustLoc(name string) *time.Location {
	l, err := time.LoadLocation(name)
	if err != nil {
		return time.UTC
	}
	return l
}

// T23: the webhook is down during a run; the run still succeeds, keeps its
// report, and the next run delivers it first. No false gap in status.json.
func TestWebhookDown(t *testing.T) {
	servers := pgServers(t)
	e, _, _ := dbEnv(t, servers[0].host, 50)
	e.destination("primary", "", 0)
	e.writePlan()
	e.hook.mu.Lock()
	e.hook.down = true
	e.hook.mu.Unlock()
	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.stdout)
	}
	st := e.status()
	first := st.Last.RunID
	if st.Last.Reported || len(st.Unreported) != 1 || st.LastSuccessAt == nil {
		t.Fatalf("%+v", st)
	}
	e.hook.mu.Lock()
	e.hook.down = false
	e.hook.mu.Unlock()
	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.stdout)
	}
	fins := e.hook.find("run.finished")
	if len(fins) != 2 || fins[0]["run_id"] != first {
		t.Fatalf("late report not delivered first: %d reports", len(fins))
	}
	if st := e.status(); len(st.Unreported) != 0 || !st.Last.Reported {
		t.Fatalf("%+v", st)
	}
}

// T24: 40 days of snapshots leave exactly the GFS set; maintain forgets
// an item only when its newest backup run succeeded and passed check
// (rule 1); a backup never forgets; pinned snapshots survive.
func TestRetention(t *testing.T) {
	servers := pgServers(t)
	e, it, _ := dbEnv(t, servers[0].host, 20)
	e.plan.Retention = contract.Retention{Last: 3, Daily: 7, Weekly: 4}
	p := e.destination("primary", "", 0)
	e.writePlan()
	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.stdout)
	}
	// 40 simulated daily runs before today, with the runner's tags.
	start := time.Now().AddDate(0, 0, -40)
	for d := 0; d < 40; d++ {
		at := start.AddDate(0, 0, d).Format("2006-01-02 15:04:05")
		run := fmt.Sprintf("sim-%02d", d)
		for _, part := range []string{"data", "meta"} {
			tags := []string{"bb", "env:" + e.id, "run:" + run, "item:" + it.ID, "kind:database", "part:" + part}
			if d == 3 {
				tags = append(tags, "pinned")
			}
			args := []string{"backup", "--host", "brewless-backup", "--time", at, "--stdin", "--stdin-filename", "db/db." + part}
			for _, tg := range tags {
				args = append(args, "--tag", tg)
			}
			cmd := exec.Command("restic", append([]string{"-o", "s3.bucket-lookup=path", "--no-cache"}, args...)...)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + e.work, "RESTIC_REPOSITORY=s3:" + p.Endpoint + "/" + p.Bucket + "/" + p.Prefix,
				"RESTIC_PASSWORD=" + e.password, "AWS_ACCESS_KEY_ID=" + os.Getenv("BB_IT_S3_ACCESS"), "AWS_SECRET_ACCESS_KEY=" + os.Getenv("BB_IT_S3_SECRET")}
			cmd.Stdin = strings.NewReader("day " + run)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
		}
	}
	count := func() int { return len(e.snapshots(p, "item:"+it.ID, "part:data")) }
	// A backup in which the item fails: the backup forgets nothing, and
	// neither does maintain, because the item's newest run failed.
	good := e.dbCreds(it.ID)
	e.dbSecret(it.ID, map[string]any{"user": "postgres", "password": "x", "host": "no-such-host.invalid", "port": 5432, "sslmode": "disable"})
	before := count()
	if r := e.run("backup"); r.code != 2 { // the configuration still succeeds
		t.Fatalf("exit %d\n%s", r.code, r.stdout)
	}
	if r := e.run("maintain"); r.code != 0 {
		t.Fatalf("maintain exit %d\n%s", r.code, r.stdout)
	}
	if after := count(); after != before {
		t.Fatalf("forgotten after a failed run of the item: %d → %d", before, after)
	}
	// A good backup forgets nothing by itself; maintain then applies the
	// policy per item and part.
	e.dbSecret(it.ID, good)
	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.stdout)
	}
	if after := count(); after != before+1 {
		t.Fatalf("a backup forgot: %d → %d", before, after)
	}
	if r := e.run("maintain"); r.code != 0 {
		t.Fatalf("maintain exit %d\n%s", r.code, r.stdout)
	}
	data := e.snapshots(p, "item:"+it.ID, "part:data")
	meta := e.snapshots(p, "item:"+it.ID, "part:meta")
	var pinned int
	for _, s := range data {
		for _, tg := range s["tags"].([]any) {
			if tg == "pinned" {
				pinned++
			}
		}
	}
	// keep-last 3 ∪ keep-daily 7 ∪ keep-weekly 4 ∪ pinned, over 43 daily snapshots.
	if len(data) < 7 || len(data) > 12 || pinned != 1 || len(meta) != len(data) {
		t.Fatalf("after forget: %d data, %d meta, %d pinned", len(data), len(meta), pinned)
	}
	measurement(t, map[string]any{"test": "T24", "kept_data_snapshots": len(data), "policy": "last 3, daily 7, weekly 4, 1 pinned, 43 days"})
}
