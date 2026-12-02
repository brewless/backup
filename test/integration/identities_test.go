//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/keys"
	"github.com/brewless/backup/internal/s3"
)

// BL-398, T-D2: the runner identity may delete in a repository only under
// locks/ and .brewless-test/, and in the state bucket write only status.json,
// runs/, kit/ and handover/ (scripts/it.sh gives the MinIO user bbit-runner
// exactly that).
// backup, the copy to a secondary, run test-destination and run
// recovery-key all succeed with it, and none is refused a delete; forget,
// prune, pin, unpin and remove-key run as maintain with the prune identity.
func TestRunnerDeletesOnlyLocks(t *testing.T) {
	need(t, "BB_IT_S3_RUNNER_ACCESS", "BB_IT_S3_RUNNER_SECRET")
	servers := pgServers(t)
	e, it, _ := dbEnv(t, servers[0].host, 50)
	e.plan.Retention = contract.Retention{Last: 3}
	p := e.destination("primary", "", 0)
	sec := e.destination("secondary", "", 0)
	// keep-monthly would also keep the oldest snapshot (restic keeps it
	// while there are fewer months than the limit); last 3 alone is plainer.
	e.plan.Destinations[1].Retention = &contract.Retention{Last: 3}
	e.writePlan()
	ctx := context.Background()
	rootAccess, rootSecret := os.Getenv("BB_IT_S3_ACCESS"), os.Getenv("BB_IT_S3_SECRET")
	runnerAccess, runnerSecret := os.Getenv("BB_IT_S3_RUNNER_ACCESS"), os.Getenv("BB_IT_S3_RUNNER_SECRET")
	as := func(access, secret string) {
		e.vars["BB_ACCESS_KEY"], e.vars["BB_SECRET_KEY"] = access, secret
		for _, d := range []contract.Destination{p, sec} {
			e.vars["BB_DEST_"+strings.ToUpper(d.ID)+"_ACCESS_KEY"] = access
			e.vars["BB_DEST_"+strings.ToUpper(d.ID)+"_SECRET_KEY"] = secret
		}
	}
	var logs []string
	runOK := func(args ...string) result {
		t.Helper()
		r := e.run(args...)
		logs = append(logs, r.stdout)
		if r.code != 0 {
			t.Fatalf("%v exit %d\n%s", args, r.code, r.stdout)
		}
		return r
	}
	lastRun := func() map[string]any {
		fins := e.hook.find("run.finished")
		return fins[len(fins)-1]
	}

	// The policy is in force: the runner's key cannot delete a pack index.
	runnerS3 := s3.New(p.Endpoint, p.Region, runnerAccess, runnerSecret, true)
	if _, err := runnerS3.Put(ctx, p.Bucket, "repo/index/probe", []byte("x"), nil); err != nil {
		t.Fatal(err)
	}
	if err := runnerS3.Delete(ctx, p.Bucket, "repo/index/probe"); !s3.IsDenied(err) {
		t.Fatalf("the runner's key deleted outside locks/: %v", err)
	}
	// Remove every version, so the probe leaves no delete marker behind.
	if vs, err := admin(t).ListVersions(ctx, p.Bucket, "repo/index/probe"); err == nil {
		for _, v := range vs {
			admin(t).DeleteVersion(ctx, p.Bucket, v.Key, v.VersionID, false)
		}
	}
	// Nor rewrite plan.json, which steers what maintain forgets.
	if _, err := runnerS3.Put(ctx, e.state, e.id+"/plan.json", []byte("{}"), nil); !s3.IsDenied(err) {
		t.Fatalf("the runner's key wrote plan.json: %v", err)
	}

	// ---- the runner ----
	as(runnerAccess, runnerSecret)
	for i := 0; i < 4; i++ {
		runOK("backup")
	}
	runOK("backup")
	for _, d := range []contract.Destination{p, sec} {
		runOK("run", "test-destination", "--request", e.request("test-destination", map[string]any{"test_destination": map[string]any{"destination": d.ID}}))
		dt := e.hook.find("destination.tested")
		data := dt[len(dt)-1]["data"].(map[string]any)
		if data["ok"] != true || data["capabilities"].(map[string]any)["delete"] != true {
			t.Fatalf("test-destination %s: %v", d.ID, data)
		}
	}
	_, pub, _ := keys.NewKeyPair()
	runOK("run", "recovery-key", "--request", e.request("recovery-key", map[string]any{"recovery_key": map[string]any{"public_key": pub, "replaces": []string{}}}))
	ho := e.hook.find("key.handover")
	keyIDs := ho[len(ho)-1]["data"].(map[string]any)["key_ids"].(map[string]any)
	if len(keyIDs) != 2 {
		t.Fatalf("recovery key ids: %v", keyIDs)
	}
	if r := e.run("run", "remove-key", "--request", e.request("remove-key", map[string]any{"remove_key": map[string]any{"key_ids": keyIDs}})); r.code != 5 {
		t.Fatalf("run remove-key exit %d, want 5: it belongs to maintain\n%s", r.code, r.stdout)
	}
	for _, l := range logs {
		if strings.Contains(l, "AccessDenied") || strings.Contains(l, "Access Denied") {
			t.Fatalf("a runner command was refused something:\n%s", l)
		}
	}
	// Nothing outside locks/ was deleted, on either destination.
	for _, d := range []contract.Destination{p, sec} {
		versions, err := admin(t).ListVersions(ctx, d.Bucket, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range versions {
			if v.DeleteMarker && !strings.HasPrefix(v.Key, "repo/locks/") && !strings.HasPrefix(v.Key, "repo/.brewless-test/") {
				t.Errorf("%s: %s was deleted by the runner", d.ID, v.Key)
			}
		}
	}
	for _, d := range []contract.Destination{p, sec} {
		if n := len(e.snapshots(d, "item:"+it.ID, "part:data")); n != 5 {
			t.Fatalf("%s holds %d data snapshots after 5 backups; a backup forgot", d.ID, n)
		}
	}

	// ---- the prune identity ----
	as(rootAccess, rootSecret)
	// The newest recovery point, to pin: the last backup's run.
	point := ""
	for _, f := range e.hook.find("run.finished") {
		if f["data"].(map[string]any)["command"] == "backup" {
			point = "run:" + f["run_id"].(string)
		}
	}
	e.pruneToday()
	runOK("maintain")
	for _, x := range lastRun()["data"].(map[string]any)["destinations"].([]any) {
		m := x.(map[string]any)
		if m["status"] != "successful" || m["checked"] != true || m["forgotten"].(float64) < 2 {
			t.Errorf("maintain on %s: %v", m["id"], m)
		}
	}
	for _, d := range []contract.Destination{p, sec} {
		if snaps := e.snapshots(d, "item:"+it.ID, "part:data"); len(snaps) != 3 {
			var seen []string
			for _, s := range snaps {
				seen = append(seen, fmt.Sprint(s["time"], s["tags"]))
			}
			t.Errorf("%s (%s) holds %d data snapshots after maintain, want 3:\n%s", d.ID, d.Role, len(snaps), strings.Join(seen, "\n"))
		}
	}
	pinned := func(d contract.Destination) int {
		n := 0
		for _, s := range e.snapshots(d, point) {
			for _, tg := range s["tags"].([]any) {
				if tg == "pinned" {
					n++
				}
			}
		}
		return n
	}
	tagged := func(want bool) {
		t.Helper()
		ev := e.hook.find("point.tagged")
		data := ev[len(ev)-1]["data"].(map[string]any)
		if data["point"] != point || data["pinned"] != want || len(data["destinations"].([]any)) != 2 {
			t.Fatalf("point.tagged: %v", data)
		}
		for _, x := range data["destinations"].([]any) {
			if m := x.(map[string]any); m["status"] != "successful" || m["repository_id"] == nil {
				t.Errorf("point.tagged: %v", m)
			}
		}
	}
	runOK("maintain", "--request", e.request("pin", map[string]any{"pin": map[string]any{"point": point}}))
	tagged(true)
	for _, d := range []contract.Destination{p, sec} {
		if n, all := pinned(d), len(e.snapshots(d, point)); n == 0 || n != all {
			t.Errorf("%s: %d of %d snapshots of %s pinned", d.ID, n, all, point)
		}
	}
	runOK("maintain", "--request", e.request("unpin", map[string]any{"pin": map[string]any{"point": point}}))
	tagged(false)
	for _, d := range []contract.Destination{p, sec} {
		if n := pinned(d); n != 0 {
			t.Errorf("%s: %d snapshots still pinned after unpin", d.ID, n)
		}
	}
	runOK("maintain", "--request", e.request("remove-key", map[string]any{"remove_key": map[string]any{"key_ids": keyIDs}}))
	out, err := e.restic(p, e.password, "key", "list", "--json")
	var ks []map[string]any
	json.Unmarshal(out, &ks)
	if err != nil || len(ks) != 1 {
		t.Fatalf("keys after remove-key: %v %s", err, out)
	}

	// The runner still backs up after maintain rewrote the repository.
	as(runnerAccess, runnerSecret)
	runOK("backup")
}
