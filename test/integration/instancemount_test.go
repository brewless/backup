//go:build integration

package integration

import (
	"strings"
	"testing"

	"github.com/brewless/backup/internal/contract"
)

// BL-441, contract "Commands": the job (`backup`, --source copy) never
// mounts and reports a bucket with source mount as skipped, without an
// error, so its run stays successful. The temporary Instance then runs
// `backup --source mount --run <the job's run id>` with JOB_RUN_ID
// <run id>-mount: only the mount buckets, tagged run:<the job's run id> so
// the recovery point stays one, into the primary only, without any
// secondary's credentials (T-K6). The next job run copies them there.
func TestInstanceMountJoinsTheJobsPoint(t *testing.T) {
	e := newEnv(t)
	e.password = "runner-key-" + randHex(16)
	e.vars["BB_REPOSITORY_PASSWORD"] = e.password
	e.plan.Secrets = false
	e.writeEnvSnapshot("", 1)
	c := admin(t)
	small, large := "small-"+randHex(3), "large-"+randHex(3)
	for _, b := range []string{small, large} {
		bucket(t, b, "", 0)
		for _, k := range []string{"a.txt", "dir/b.txt"} {
			if _, err := c.Put(t.Context(), b, k, []byte(b+" "+k), nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	copied := contract.Item{ID: ulid(), Kind: "bucket", Name: small, Region: "fr-par", Exclude: []string{}, Shard: "none"}
	mounted := contract.Item{ID: ulid(), Kind: "bucket", Name: large, Region: "fr-par", Exclude: []string{}, Shard: "none", Source: "mount"}
	e.plan.Items = []contract.Item{copied, mounted}
	p := e.destination("primary", "", 0)
	sec := e.destination("secondary", "", 0)
	e.writePlan()

	finished := func() map[string]any {
		t.Helper()
		f := e.hook.find("run.finished")
		if len(f) == 0 {
			t.Fatal("no run.finished")
		}
		return f[len(f)-1]
	}
	itemOf := func(rep map[string]any, id string) map[string]any {
		for _, it := range rep["data"].(map[string]any)["items"].([]any) {
			if m := it.(map[string]any); m["id"] == id {
				return m
			}
		}
		return nil
	}

	// The job.
	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("job backup exit %d\n%s", r.code, r.stdout)
	}
	job := finished()
	runID := job["run_id"].(string)
	if job["data"].(map[string]any)["status"] != "successful" {
		t.Fatalf("a bucket left to the Instance made the job's run %v", job["data"].(map[string]any)["status"])
	}
	m := itemOf(job, mounted.ID)
	if m == nil || m["status"] != "skipped" || m["error"] != nil {
		t.Fatalf("the job's mount item: %v", m)
	}
	if itemOf(job, copied.ID)["status"] != "successful" {
		t.Fatalf("the job's copy item: %v", itemOf(job, copied.ID))
	}
	if n := len(e.snapshots(p, "item:"+mounted.ID)); n != 0 {
		t.Fatalf("the job backed up the mount bucket: %d snapshots", n)
	}

	// Wrong flags are refused before anything runs.
	for _, args := range [][]string{{"backup", "--source", "mount"}, {"backup", "--run", runID}, {"backup", "--source", "other"}, {"backup", "--source", "mount", "--run", "../x"}} {
		if r := e.run(args...); r.code != 5 {
			t.Fatalf("%v: exit %d, want 5\n%s", args, r.code, r.stdout)
		}
	}

	// The Instance: its own run id from JOB_RUN_ID, no secondary credentials.
	secAccess, secSecret := "BB_DEST_"+strings.ToUpper(sec.ID)+"_ACCESS_KEY", "BB_DEST_"+strings.ToUpper(sec.ID)+"_SECRET_KEY"
	keepAccess, keepSecret := e.vars[secAccess], e.vars[secSecret]
	delete(e.vars, secAccess)
	delete(e.vars, secSecret)
	e.vars["JOB_RUN_ID"] = runID + "-mount"
	if r := e.run("backup", "--source", "mount", "--run", runID); r.code != 0 {
		t.Fatalf("Instance backup exit %d\n%s", r.code, r.stdout)
	}
	delete(e.vars, "JOB_RUN_ID")
	e.vars[secAccess], e.vars[secSecret] = keepAccess, keepSecret
	inst := finished()
	if inst["run_id"] != runID+"-mount" {
		t.Fatalf("the Instance reports as %v, want %s-mount", inst["run_id"], runID)
	}
	items := inst["data"].(map[string]any)["items"].([]any)
	if len(items) != 1 || itemOf(inst, mounted.ID)["status"] != "successful" || inst["data"].(map[string]any)["status"] != "successful" {
		t.Fatalf("the Instance's run: %v", inst["data"])
	}
	started := e.hook.find("run.started")
	if started[len(started)-1]["run_id"] != runID+"-mount" {
		t.Fatalf("run.started as %v", started[len(started)-1]["run_id"])
	}
	for _, d := range inst["data"].(map[string]any)["destinations"].([]any) {
		dm := d.(map[string]any)
		want := "successful"
		if dm["id"] == sec.ID {
			want = "skipped"
		}
		if dm["status"] != want || (want == "skipped" && dm["error"] != nil) {
			t.Fatalf("the Instance's destination %v, want %s", dm, want)
		}
	}
	if n := len(e.snapshots(sec, "item:"+mounted.ID)); n != 0 {
		t.Fatalf("the Instance wrote to the secondary: %d snapshots", n)
	}

	// The next job run's restic copy takes the Instance's snapshots to the secondary.
	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("second job backup exit %d\n%s", r.code, r.stdout)
	}

	// One recovery point: the job's run tag holds both buckets and the
	// configuration, on the primary and on the secondary, and nothing
	// carries the -mount id.
	for _, d := range []contract.Destination{p, sec} {
		kinds := map[string]int{}
		for _, s := range e.snapshots(d, "run:"+runID) {
			for _, tag := range s["tags"].([]any) {
				if v, ok := strings.CutPrefix(tag.(string), "item:"); ok {
					kinds[v]++
				}
			}
		}
		if kinds[copied.ID] != 1 || kinds[mounted.ID] != 1 || kinds[e.id] != 1 {
			t.Fatalf("%s: the point run:%s holds %v", d.Role, runID, kinds)
		}
		if n := len(e.snapshots(d, "run:"+runID+"-mount")); n != 0 {
			t.Fatalf("%s: %d snapshots tagged with the Instance's report id", d.Role, n)
		}
	}
}
