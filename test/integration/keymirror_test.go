//go:build integration

package integration

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/brewless/backup/internal/contract"
)

// The runner key's second copy (BL-401): backup writes it to the secret of
// the same name in the mirror region, once, and a restore of another
// environment reads the old environment's repository with that copy.
func TestRunnerKeyMirror(t *testing.T) {
	old, src := buildEnv(t)
	primary := old.destination("primary", "", 0)
	sha := "abcdef1234567"
	archive := old.release(src, sha, 256<<10)
	mirror := old.api.secretIn("nl-ams", "brewless-backup-app-production", []byte("\n"))
	old.plan.RunnerKeyMirror = &contract.KeyMirror{Region: "nl-ams", Secret: mirror}
	old.writePlan()

	for i := 0; i < 2; i++ {
		if r := old.run("backup"); r.code != 0 {
			t.Fatalf("exit %d\n%s", r.code, r.stdout)
		}
	}
	if got := string(old.api.latest(mirror)); got != old.password {
		t.Fatalf("mirror holds %q", got)
	}
	if n := old.api.versions(mirror); n != 2 {
		t.Fatalf("a second backup wrote the mirror again: %d versions", n)
	}

	// The rebuilt environment: its own state and plan, without the old
	// environment's key. It dumps the build context of the old repository.
	run := old.status().Last.RunID
	e := newEnv(t)
	e.api = old.api
	e.vars["BB_DEV_SCW_API"] = old.api.URL
	e.plan.Secrets = false
	e.destination("primary", "", 0)
	e.writePlan()
	e.writeEnvSnapshot("", 1)
	foreign := map[string]any{
		"destination": map[string]any{"id": primary.ID, "role": "primary", "kind": "scaleway", "region": primary.Region, "endpoint": primary.Endpoint,
			"bucket": primary.Bucket, "prefix": primary.Prefix, "path_style": true, "lock": nil, "retention": nil},
		"key": map[string]any{"region": "nl-ams", "secret": mirror},
	}
	// The source bucket of the target region, where a build looks for the commit.
	target := "source-" + randHex(4)
	bucket(t, target, "", 0)
	reqID := e.request("dump", map[string]any{"dump": map[string]any{
		"point": "run:" + run, "destination": primary.ID, "item": old.id, "path": "build/" + sha + ".tar", "repository": foreign,
		"upload": map[string]any{"bucket": target, "key": "source/app/" + sha + ".tar", "region": "nl-ams", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}}})
	if r := e.run("run", "dump", "--request", reqID); r.code != 0 {
		t.Fatalf("dump from the old repository: exit %d\n%s", r.code, r.stdout)
	}
	// Written as it is, without zstd: the build reads it as any uploaded source.
	got, _, err := admin(t).GetBytes(context.Background(), target, "source/app/"+sha+".tar")
	if err != nil || !bytes.Equal(got, archive) {
		t.Fatalf("source in the target region: %v (%d of %d bytes)", err, len(got), len(archive))
	}

	// Without a key in the mirror the request fails as a missing secret, and reads nothing.
	empty := e.api.secretIn("nl-ams", "brewless-backup-app-empty", []byte("\n"))
	foreign["key"] = map[string]any{"region": "nl-ams", "secret": empty}
	reqID = e.request("dump", map[string]any{"dump": map[string]any{
		"point": "run:" + run, "destination": primary.ID, "item": old.id, "path": "build/" + sha + ".tar", "repository": foreign,
		"upload": map[string]any{"bucket": e.state, "key": e.id + "/downloads/none.tar.zst", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}}})
	if r := e.run("run", "dump", "--request", reqID); r.code == 0 {
		t.Fatal("a dump without the old key succeeded")
	}
	fins := e.hook.find("restore.finished")
	last := fins[len(fins)-1]["data"].(map[string]any)
	if last["error"].(map[string]any)["code"] != contract.ErrSecretMissing {
		t.Fatalf("error: %v", last["error"])
	}
}
