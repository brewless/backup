package runner

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/contract/schematest"
	"github.com/brewless/backup/internal/exitcode"
	"github.com/brewless/backup/internal/ids"
	"github.com/brewless/backup/internal/state"
)

func putRun(t *testing.T, f *fixture, fin contract.RunFinished) {
	t.Helper()
	id := ids.UUID()
	rf := state.RunFile{Report: contract.Report{Version: 1, Event: contract.EventRunFinished, Environment: envID, RunID: id, At: fin.FinishedAt, Data: fin}}
	b, _ := json.Marshal(rf)
	f.s3.PutObject("state", envID+"/runs/"+id+".json", b, nil)
}

// Retention safety rule 1: maintain forgets an item on a destination only
// when that item's newest backup run succeeded there and passed check.
func TestCleanItemsFollowsTheNewestBackupRunPerItem(t *testing.T) {
	f := newFixture(t)
	r := f.runner(t, "maintain")
	primary, _ := r.Plan.Primary()
	secondary := r.Plan.Secondaries()[0]
	a, b, c := "01m50050fz9g3ap6az4zajqk2a", "01m50050fz9g3ap6az4zajqk2b", "01m50050fz9g3ap6az4zajqk2c"
	both := map[string]string{primary.ID: "s1", secondary.ID: "s2"}
	onlyPrimary := map[string]string{primary.ID: "s3"}
	checked := []contract.DestResult{{ID: primary.ID, Checked: true}, {ID: secondary.ID, Checked: true}}
	t0 := time.Date(2026, 12, 1, 3, 30, 0, 0, time.UTC)
	item := func(id, status string, snaps map[string]string) contract.ItemResult {
		return contract.ItemResult{ID: id, Status: status, SnapshotIDs: snaps}
	}
	// Oldest: every item fine everywhere.
	putRun(t, f, contract.RunFinished{Command: "backup", StartedAt: t0, Destinations: checked,
		Items: []contract.ItemResult{item(a, contract.StatusSuccessful, both), item(b, contract.StatusSuccessful, both), item(c, contract.StatusSuccessful, both)}})
	// Newer: a failed; b only reached the primary (the copy failed).
	putRun(t, f, contract.RunFinished{Command: "backup", StartedAt: t0.Add(24 * time.Hour),
		Destinations: []contract.DestResult{{ID: primary.ID, Checked: true}, {ID: secondary.ID}},
		Items:        []contract.ItemResult{item(a, contract.StatusFailed, map[string]string{}), item(b, contract.StatusSuccessful, onlyPrimary)}})
	// Newest, but not a backup: ignored.
	putRun(t, f, contract.RunFinished{Command: "maintain", StartedAt: t0.Add(48 * time.Hour)})

	clean, err := r.cleanItems(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]bool{
		primary.ID:   {a: false, b: true, c: true},
		secondary.ID: {a: false, b: false, c: true},
	}
	for d, items := range want {
		for it, ok := range items {
			if clean[d][it] != ok {
				t.Errorf("destination %s item %s: forget allowed %v, want %v", d, it, clean[d][it], ok)
			}
		}
	}
}

// The request kinds that delete repository files run only under maintain
// (the prune identity), every other kind only under run.
func TestRequestKindsFollowTheIdentity(t *testing.T) {
	cases := []struct{ command, kind, body string }{
		{"maintain", "test-destination", `"test_destination":{"destination":"01m9aaa0000000000000000000"}`},
		{"run", "remove-key", `"remove_key":{"key_ids":{"01m9aaa0000000000000000000":"abcd1234"}}`},
		{"run", "pin", `"pin":{"point":"run:x"}`},
	}
	for _, tc := range cases {
		t.Run(tc.command+" "+tc.kind, func(t *testing.T) {
			f := newFixture(t)
			id := "01m9req0000000000000000000"
			raw := `{"version":1,"id":"` + id + `","environment":"` + envID + `","kind":"` + tc.kind + `","written_at":"2026-12-02T10:00:00Z","expires_at":"2999-01-01T00:00:00Z",` + tc.body + `}`
			f.s3.PutObject("state", envID+"/requests/"+id+".json", []byte(raw), nil)
			r := f.runner(t, tc.command)
			r.RequestID = id
			if err := r.Begin(context.Background()); err != nil {
				t.Fatal(err)
			}
			kind := tc.kind
			if tc.command == "maintain" {
				kind = ""
			}
			if code := r.RunRequest(context.Background(), kind, id); code != exitcode.Failed {
				t.Fatalf("exit %d, want %d", code, exitcode.Failed)
			}
			ev := f.hook.events()
			data := ev[len(ev)-1]["data"].(map[string]any)
			if data["command"] != tc.command || data["error"].(map[string]any)["code"] != contract.ErrPlan {
				t.Fatalf("%v", data)
			}
			validateReports(t, f.hook)
		})
	}
}

func TestPinRequestNeedsARunPoint(t *testing.T) {
	raw := []byte(`{"version":1,"id":"01m9req0000000000000000000","environment":"` + envID + `","kind":"pin","written_at":"2026-12-02T10:00:00Z","expires_at":"2999-01-01T00:00:00Z","pin":{"point":"latest"}}`)
	if _, err := contract.ParseRequest(raw, envID, contract.RequestPin); err == nil {
		t.Fatal("a pin of a point that is not run:<id> was accepted")
	}
	raw = []byte(`{"version":1,"id":"01m9req0000000000000000000","environment":"` + envID + `","kind":"unpin","written_at":"2026-12-02T10:00:00Z","expires_at":"2999-01-01T00:00:00Z","pin":{"point":"run:3f2a"}}`)
	req, err := contract.ParseRequest(raw, envID, contract.RequestUnpin)
	if err != nil || req.Pin.Point != "run:3f2a" {
		t.Fatal(req, err)
	}
}

func TestPointTaggedMatchesTheSchema(t *testing.T) {
	f := newFixture(t)
	r := f.runner(t, "maintain")
	rep := r.report(contract.EventPointTagged, contract.PointTagged{Request: "01mab2c3d4e5f6g7h8j9k0m1n5", Point: "run:3f2a", Pinned: true,
		Destinations: []contract.PointTagDest{
			{ID: "01m9aaa0000000000000000000", Status: contract.StatusSuccessful},
			{ID: "01m9bbb0000000000000000000", Status: contract.StatusFailed, Error: &contract.Error{Code: contract.ErrDestinationUnreachable, Message: "down"}},
		}})
	if err := schematest.Validate("report", marshal(rep)); err != nil {
		t.Fatalf("%v\n%s", err, marshal(rep))
	}
}
