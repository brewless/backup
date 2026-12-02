//go:build integration

package integration

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/keys"
)

// BL-441, contract "Keys": rotation of the runner key. `run rotate-key`
// (runner identity) adds a key file with a new password to every
// destination and stores the password as a new version of the runner key
// secret; `maintain --request` for remove-key (prune identity) then removes
// the old key files. The recovery key is not touched.
func TestRotateKey(t *testing.T) {
	need(t, "BB_IT_S3_RUNNER_ACCESS", "BB_IT_S3_RUNNER_SECRET")
	servers := pgServers(t)
	e, _, _ := dbEnv(t, servers[0].host, 50)
	p := e.destination("primary", "", 0)
	sec := e.destination("secondary", "", 0)
	e.writePlan()
	dests := []contract.Destination{p, sec}
	secretID := e.api.secret("brewless-backup-app-production", []byte(e.password))
	e.vars["BB_RUNNER_KEY_SECRET_ID"] = secretID
	rootAccess, rootSecret := os.Getenv("BB_IT_S3_ACCESS"), os.Getenv("BB_IT_S3_SECRET")
	runnerAccess, runnerSecret := os.Getenv("BB_IT_S3_RUNNER_ACCESS"), os.Getenv("BB_IT_S3_RUNNER_SECRET")
	as := func(access, secret string) {
		e.vars["BB_ACCESS_KEY"], e.vars["BB_SECRET_KEY"] = access, secret
		for _, d := range dests {
			e.vars["BB_DEST_"+strings.ToUpper(d.ID)+"_ACCESS_KEY"] = access
			e.vars["BB_DEST_"+strings.ToUpper(d.ID)+"_SECRET_KEY"] = secret
		}
	}
	runOK := func(args ...string) result {
		t.Helper()
		r := e.run(args...)
		if r.code != 0 {
			t.Fatalf("%v exit %d\n%s", args, r.code, r.stdout)
		}
		if strings.Contains(r.stdout, "AccessDenied") || strings.Contains(r.stdout, "Access Denied") {
			t.Fatalf("%v was refused something:\n%s", args, r.stdout)
		}
		return r
	}
	opens := func(d contract.Destination, password string) bool {
		_, err := e.restic(d, password, "cat", "config")
		return err == nil
	}
	keyCount := func(d contract.Destination) int {
		out, err := e.restic(d, e.password, "key", "list", "--json")
		if err != nil {
			t.Fatalf("key list: %v", err)
		}
		return strings.Count(string(out), `"id"`)
	}
	lastRotated := func() map[string]any {
		r := e.hook.find("key.rotated")
		if len(r) == 0 {
			t.Fatal("no key.rotated report")
		}
		return r[len(r)-1]["data"].(map[string]any)
	}

	as(runnerAccess, runnerSecret)
	runOK("backup")
	priv, pub, _ := keys.NewKeyPair()
	runOK("run", "recovery-key", "--request", e.request("recovery-key", map[string]any{"recovery_key": map[string]any{"public_key": pub, "replaces": []string{}}}))
	ho := e.hook.find("key.handover")
	recovery, err := keys.Decrypt(priv, ho[len(ho)-1]["data"].(map[string]any)["ciphertext"].(string))
	if err != nil {
		t.Fatal(err)
	}

	// ---- rotate, as the runner ----
	old := e.password
	runOK("run", "rotate-key", "--request", e.request("rotate-key", map[string]any{"rotate_key": map[string]any{}}))
	data := lastRotated()
	if data["error"] != nil || data["revision"] != float64(2) {
		t.Fatalf("key.rotated: %v", data)
	}
	added, replaced := data["key_ids"].(map[string]any), data["replaced_key_ids"].(map[string]any)
	if len(added) != 2 || len(replaced) != 2 {
		t.Fatalf("key.rotated key ids: %v", data)
	}
	newPassword := strings.TrimSpace(string(e.api.latest(secretID)))
	if newPassword == old || len(newPassword) < 32 {
		t.Fatal("the runner key secret has no new version")
	}
	for _, d := range dests {
		if !opens(d, newPassword) || !opens(d, old) || !opens(d, recovery) {
			t.Fatalf("%s: until remove-key, the new, the old and the recovery key all open the repository", d.ID)
		}
	}
	// A job that mounted the old version before the rotation still works.
	runOK("backup")
	// The runner identity added key files and deleted nothing but locks.
	for _, d := range dests {
		versions, err := admin(t).ListVersions(context.Background(), d.Bucket, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range versions {
			if v.DeleteMarker && !strings.HasPrefix(v.Key, "repo/locks/") {
				t.Errorf("%s: %s was deleted by the runner", d.ID, v.Key)
			}
		}
	}

	// The same job again: the secret moved on since it mounted the key, so
	// it refuses and adds nothing.
	before := keyCount(p)
	if r := e.run("run", "rotate-key", "--request", e.request("rotate-key", map[string]any{"rotate_key": map[string]any{}})); r.code != 3 {
		t.Fatalf("rotate-key with an outdated key exit %d, want 3\n%s", r.code, r.stdout)
	}
	if data := lastRotated(); data["error"].(map[string]any)["code"] != contract.ErrStale || len(data["key_ids"].(map[string]any)) != 0 {
		t.Fatalf("outdated rotate-key: %v", data)
	}
	if keyCount(p) != before {
		t.Fatal("an outdated rotate-key added a key")
	}
	// rotate-key adds only; run refuses nothing else, maintain refuses it.
	if r := e.run("maintain", "--request", e.request("rotate-key", map[string]any{"rotate_key": map[string]any{}})); r.code == 0 {
		t.Fatal("maintain ran a rotate-key request")
	}

	// ---- remove the old key files, as the prune identity with the new key ----
	e.password = newPassword
	e.vars["BB_REPOSITORY_PASSWORD"] = newPassword
	as(rootAccess, rootSecret)
	runOK("maintain", "--request", e.request("remove-key", map[string]any{"remove_key": map[string]any{"key_ids": replaced}}))
	for _, d := range dests {
		if opens(d, old) {
			t.Fatalf("%s: the old runner key still opens the repository", d.ID)
		}
		if !opens(d, newPassword) || !opens(d, recovery) {
			t.Fatalf("%s: the new runner key or the recovery key lost access", d.ID)
		}
	}
	as(runnerAccess, runnerSecret)
	runOK("backup")

	// ---- a rotation that breaks off: nothing is stored or replaced ----
	e.vars["BB_DEST_"+strings.ToUpper(sec.ID)+"_SECRET_KEY"] = "wrong-secret-key"
	if r := e.run("run", "rotate-key", "--request", e.request("rotate-key", map[string]any{"rotate_key": map[string]any{}})); r.code != 3 {
		t.Fatalf("rotate-key with an unreachable secondary exit %d, want 3\n%s", r.code, r.stdout)
	}
	data = lastRotated()
	orphans := data["key_ids"].(map[string]any)
	if data["error"] == nil || data["revision"] != nil || len(data["replaced_key_ids"].(map[string]any)) != 0 || len(orphans) != 1 || orphans[p.ID] == nil {
		t.Fatalf("broken-off rotate-key: %v", data)
	}
	if got := strings.TrimSpace(string(e.api.latest(secretID))); got != newPassword {
		t.Fatal("a broken-off rotation changed the runner key secret")
	}
	// The key file it left opens nothing anyone has; remove-key takes it away.
	as(rootAccess, rootSecret)
	n := keyCount(p)
	runOK("maintain", "--request", e.request("remove-key", map[string]any{"remove_key": map[string]any{"key_ids": orphans}}))
	if keyCount(p) != n-1 || !opens(p, newPassword) {
		t.Fatal("remove-key of the orphaned key file")
	}
}
