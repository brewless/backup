//go:build integration

package integration

import (
	"strings"
	"testing"

	"github.com/brewless/backup/internal/contract"
)

// Full rotation (contract "Full key rotation", BL-403): every destination
// is copied into a new repository with a new master key; the secret gets
// the new password only when all of them succeeded; the old repositories
// stay and open with the new password too.
func TestFullRotation(t *testing.T) {
	servers := pgServers(t)
	e, _, _ := dbEnv(t, servers[len(servers)-1].host, 200)
	keySecret := e.api.secret("brewless-backup-app-production", []byte(e.password))
	e.vars["BB_RUNNER_KEY_SECRET_ID"] = keySecret
	p := e.destination("primary", "", 0)
	s := e.destination("secondary", "", 0)
	e.writePlan()
	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("backup exit %d\n%s", r.code, r.stdout)
	}
	before := len(e.snapshots(p))

	req := e.request("rotate", map[string]any{"rotate": map[string]any{"destinations": []map[string]any{
		{"id": p.ID, "prefix": "repo-r1"}, {"id": s.ID, "prefix": "repo-r1"},
	}}})
	if r := e.run("run", "rotate", "--request", req); r.code != 0 {
		t.Fatalf("rotate exit %d\n%s", r.code, r.stdout)
	}
	reps := e.hook.find("repository.rotated")
	if len(reps) != 1 {
		t.Fatalf("one repository.rotated: %s", e.hook.all())
	}
	data := reps[0]["data"].(map[string]any)
	if data["status"] != "successful" || data["revision"] == nil {
		t.Fatalf("%v", data)
	}
	password := string(e.api.latest(keySecret))
	if password == e.password || len(password) < 40 {
		t.Fatal("the secret did not get a new runner key")
	}

	np, ns := p, s
	np.Prefix, ns.Prefix = "repo-r1", "repo-r1"
	old := e.password
	e.password = password
	if got := len(e.snapshots(np)); got != before {
		t.Fatalf("new primary has %d snapshots, the old one %d", got, before)
	}
	if len(e.snapshots(ns)) == 0 {
		t.Fatal("new secondary is empty")
	}
	// The old repository opens with the new password until the plan points elsewhere.
	if len(e.snapshots(p)) != before {
		t.Fatal("the old repository does not open with the new password")
	}
	// The old password does not open the new repository: it has its own master key.
	if _, err := e.restic(np, old, "cat", "config"); err == nil {
		t.Fatal("the old runner key opens the new repository")
	}
	oldCfg, _ := e.restic(p, password, "cat", "config")
	newCfg, _ := e.restic(np, password, "cat", "config")
	if strings.Contains(string(newCfg), idOf(oldCfg)) {
		t.Fatal("the new repository has the old repository's id")
	}
}

// A failure leaves the secret as it was.
func TestFullRotationRefusesTheCurrentPrefix(t *testing.T) {
	servers := pgServers(t)
	e, _, _ := dbEnv(t, servers[len(servers)-1].host, 50)
	keySecret := e.api.secret("brewless-backup-app-production", []byte(e.password))
	e.vars["BB_RUNNER_KEY_SECRET_ID"] = keySecret
	p := e.destination("primary", "", 0)
	e.writePlan()
	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("backup exit %d\n%s", r.code, r.stdout)
	}
	req := e.request("rotate", map[string]any{"rotate": map[string]any{"destinations": []map[string]any{{"id": p.ID, "prefix": p.Prefix}}}})
	if r := e.run("run", "rotate", "--request", req); r.code == 0 {
		t.Fatal("rotating into the current prefix must fail")
	}
	if string(e.api.latest(keySecret)) != e.password {
		t.Fatal("a failed rotation changed the secret")
	}
	data := e.hook.find("repository.rotated")[0]["data"].(map[string]any)
	if data["status"] != "failed" || data["revision"] != nil {
		t.Fatalf("%v", data)
	}
	_ = contract.RequestRotate
}

func idOf(cfg []byte) string {
	s := string(cfg)
	if i := strings.Index(s, `"id":"`); i >= 0 {
		s = s[i+6:]
		if j := strings.Index(s, `"`); j >= 0 {
			return s[:j]
		}
	}
	return "\x00"
}
