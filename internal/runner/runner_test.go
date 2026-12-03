package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/contract/schematest"
	"github.com/brewless/backup/internal/exitcode"
	"github.com/brewless/backup/internal/logx"
	"github.com/brewless/backup/internal/restic"
	"github.com/brewless/backup/internal/s3/s3test"
	"github.com/brewless/backup/internal/scrub"
	"github.com/brewless/backup/internal/webhook"
)

const envID = "01m4zwek75be66z5a1xnm9v2e1"

type hook struct {
	*httptest.Server
	mu     sync.Mutex
	bodies [][]byte
	down   bool
	secret string
}

func newHook(secret string) *hook {
	h := &hook{secret: secret}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.down {
			w.WriteHeader(503)
			return
		}
		if err := webhook.Verify(h.secret, r.Header.Get("X-Brewless-Timestamp"), r.Header.Get("X-Brewless-Signature"), b, time.Now()); err != nil {
			w.WriteHeader(401)
			return
		}
		h.bodies = append(h.bodies, b)
		w.WriteHeader(204)
	}))
	return h
}

func (h *hook) events() []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []map[string]any
	for _, b := range h.bodies {
		var m map[string]any
		json.Unmarshal(b, &m)
		out = append(out, m)
	}
	return out
}

type fixture struct {
	s3   *s3test.Server
	hook *hook
	env  map[string]string
	log  *bytes.Buffer
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	srv := s3test.New()
	t.Cleanup(srv.Close)
	srv.Bucket("state")
	plan, _ := schematest.ReadExample("plan.json")
	srv.PutObject("state", envID+"/plan.json", plan, nil)
	h := newHook("whsec-Very-Secret-0123456789")
	t.Cleanup(h.Close)
	f := &fixture{s3: srv, hook: h, log: &bytes.Buffer{}}
	f.env = map[string]string{
		"BB_ORGANISATION": "coding-agency", "BB_ENVIRONMENT": envID, "BB_REGION": "fr-par", "BB_PROJECT_ID": "p",
		"BB_STATE_BUCKET": "state", "BB_STATE_REGION": "fr-par", "BB_STATE_PREFIX": envID + "/",
		"BB_ACCESS_KEY": "SCWAAAAAAAAAAAAAAAAA", "BB_SECRET_KEY": "11111111-2222-4333-8444-555555555555",
		"BB_REPOSITORY_PASSWORD": "RunnerKey/Abc+def0123456789XYZabc=", "BB_WEBHOOK_URL": h.URL,
		"BB_WEBHOOK_SECRET": "whsec-Very-Secret-0123456789", "BB_DEV_S3_ENDPOINT": srv.URL,
		"BB_DEV_SECRETS_DIR": t.TempDir(), "BB_DEV_WORK_DIR": t.TempDir(),
	}
	logx.SetOutput(f.log, true)
	t.Cleanup(func() { logx.SetOutput(io.Discard, false) })
	return f
}

func (f *fixture) runner(t *testing.T, command string) *Runner {
	t.Helper()
	env, err := LoadEnv(func(k string) string { return f.env[k] })
	if err != nil {
		t.Fatal(err)
	}
	r := New(env, command, "schedule")
	r.Hook.Delays = nil
	if err := r.LoadPlan(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r
}

func (f *fixture) status(t *testing.T) *contract.Status {
	t.Helper()
	b := f.s3.Object("state", envID+"/status.json")
	if b == nil {
		t.Fatal("no status.json")
	}
	if err := schematest.Validate("status", b); err != nil {
		t.Fatalf("status.json does not match the schema: %v\n%s", err, b)
	}
	var st contract.Status
	json.Unmarshal(b, &st)
	return &st
}

func validateReports(t *testing.T, h *hook) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, b := range h.bodies {
		if err := schematest.Validate("report", b); err != nil {
			t.Errorf("report does not match the schema: %v\n%s", err, b)
		}
	}
}

func putStatus(f *fixture, running *contract.Running) {
	st := contract.Status{Version: 1, Environment: envID, Runner: "1.0.0", UpdatedAt: time.Now().UTC(), Running: running, Unreported: []string{}, Destinations: map[string]*contract.DestStatus{}}
	b, _ := json.Marshal(st)
	f.s3.PutObject("state", envID+"/status.json", b, nil)
}

func TestOverlapGuardRefuses(t *testing.T) {
	f := newFixture(t)
	putStatus(f, &contract.Running{RunID: "other-run", Command: "backup", StartedAt: time.Now().Add(-time.Hour).UTC(), HeartbeatAt: time.Now().Add(-time.Minute).UTC()})
	r := f.runner(t, "backup")
	err := r.Begin(context.Background())
	var ref *Refused
	if !errors.As(err, &ref) || ref.Reason != "overlap" || ref.Running != "other-run" {
		t.Fatalf("got %v", err)
	}
	if code := r.ReportRefused(context.Background(), ref); code != exitcode.Refused {
		t.Fatal(code)
	}
	ev := f.hook.events()
	if len(ev) != 1 || ev[0]["event"] != "run.refused" || ev[0]["data"].(map[string]any)["running_run_id"] != "other-run" {
		t.Fatalf("%v", ev)
	}
	validateReports(t, f.hook)
	if f.status(t).Running.RunID != "other-run" {
		t.Fatal("the refused run changed status.json")
	}
}

func TestStaleRunIsTakenOver(t *testing.T) {
	f := newFixture(t)
	putStatus(f, &contract.Running{RunID: "dead-run", Command: "backup", StartedAt: time.Now().Add(-3 * time.Hour).UTC(), HeartbeatAt: time.Now().Add(-11 * time.Minute).UTC()})
	r := f.runner(t, "backup")
	if err := r.Begin(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer r.stopHeartbeat()
	if !r.abandoned {
		t.Fatal("not marked as a takeover")
	}
	var rf map[string]any
	json.Unmarshal(f.s3.Object("state", envID+"/runs/dead-run.json"), &rf)
	data := rf["data"].(map[string]any)
	if data["status"] != "failed" || data["error"].(map[string]any)["code"] != "abandoned" {
		t.Fatalf("%v", rf)
	}
	ev := f.hook.events()
	if len(ev) != 2 || ev[0]["run_id"] != "dead-run" || ev[1]["event"] != "run.started" {
		t.Fatalf("expected the abandoned run resent before run.started: %v", ev)
	}
	st := f.status(t)
	if st.Running == nil || st.Running.RunID != r.RunID || len(st.Unreported) != 0 || !st.Last.Reported {
		t.Fatalf("%+v", st)
	}
	validateReports(t, f.hook)
}

// T23: with Brewless unreachable the run still finishes, keeps its report
// in runs/ and unreported, and the next run delivers it first.
func TestUnreportedIsResent(t *testing.T) {
	f := newFixture(t)
	f.hook.down = true
	r := f.runner(t, "maintain")
	if err := r.Begin(context.Background()); err != nil {
		t.Fatal(err)
	}
	fin := contract.RunFinished{Command: "maintain", Status: contract.StatusSuccessful, StartedAt: r.Started}
	if code := r.Finish(context.Background(), fin, nil, nil); code != 0 {
		t.Fatal(code)
	}
	st := f.status(t)
	if st.Running != nil || st.Last.RunID != r.RunID || st.Last.Reported || len(st.Unreported) != 1 || st.NextRunAt == nil {
		t.Fatalf("%+v", st)
	}
	if err := schematest.Validate("report", f.s3.Object("state", envID+"/runs/"+r.RunID+".json")); err != nil {
		t.Fatalf("runs/ file is not a report: %v", err)
	}

	f.hook.down = false
	r2 := f.runner(t, "maintain")
	if err := r2.Begin(context.Background()); err != nil {
		t.Fatal(err)
	}
	r2.Finish(context.Background(), contract.RunFinished{Command: "maintain", Status: contract.StatusSuccessful, StartedAt: r2.Started}, nil, nil)
	ev := f.hook.events()
	if len(ev) != 3 || ev[0]["run_id"] != r.RunID || ev[0]["event"] != "run.finished" {
		t.Fatalf("%v", ev)
	}
	if st := f.status(t); len(st.Unreported) != 0 || !st.Last.Reported {
		t.Fatalf("%+v", st)
	}
	validateReports(t, f.hook)
}

func TestWrongEnvironmentAndNewerPlanAreRefused(t *testing.T) {
	f := newFixture(t)
	plan, _ := schematest.ReadExample("plan.json")
	f.s3.PutObject("state", envID+"/plan.json", bytes.Replace(plan, []byte(envID), []byte("01m4zwek75be66z5a1xnm9v2e2"), 1), nil)
	env, _ := LoadEnv(func(k string) string { return f.env[k] })
	r := New(env, "backup", "schedule")
	var ref *Refused
	if err := r.LoadPlan(context.Background()); !errors.As(err, &ref) || ref.Reason != "wrong_environment" {
		t.Fatalf("%v", err)
	}
	f.s3.PutObject("state", envID+"/plan.json", bytes.Replace(plan, []byte(`"version": 1`), []byte(`"version": 2`), 1), nil)
	if err := r.LoadPlan(context.Background()); !errors.As(err, &ref) || ref.Reason != "version_too_new" {
		t.Fatalf("%v", err)
	}
	r.ReportRefused(context.Background(), ref)
	validateReports(t, f.hook)
}

func TestMissingVariablesAreConfigErrors(t *testing.T) {
	_, err := LoadEnv(func(k string) string { return "" })
	var ce *ConfigError
	if !errors.As(err, &ce) || !strings.Contains(ce.Msg, "BB_SECRET_KEY") {
		t.Fatal(err)
	}
}

func TestExpiredRequestIsRefused(t *testing.T) {
	f := newFixture(t)
	req, _ := schematest.ReadExample("request-restore.json")
	var m map[string]any
	json.Unmarshal(req, &m)
	f.s3.PutObject("state", envID+"/requests/"+m["id"].(string)+".json", req, nil) // expired in 2026-12-02 10:00? use a past date
	m["expires_at"] = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	b, _ := json.Marshal(m)
	f.s3.PutObject("state", envID+"/requests/"+m["id"].(string)+".json", b, nil)
	r := f.runner(t, "run")
	r.RequestID = m["id"].(string)
	if err := r.Begin(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code := r.RunRequest(context.Background(), "restore", m["id"].(string)); code != exitcode.Refused {
		t.Fatal(code)
	}
	ev := f.hook.events()
	last := ev[len(ev)-1]
	if last["event"] != "run.refused" || last["data"].(map[string]any)["reason"] != "expired_request" || last["data"].(map[string]any)["request"] != m["id"] {
		t.Fatal(last)
	}
	if f.s3.Object("state", envID+"/requests/"+m["id"].(string)+".json") != nil {
		t.Fatal("expired request not removed")
	}
	if f.status(t).Running != nil {
		t.Fatal("guard not released")
	}
}

// T-K1: known secrets sent through every path the runner writes to
// (its own log, a tool's stderr, error messages, reports) never come out.
func TestNoSecretsInLogsOrReports(t *testing.T) {
	f := newFixture(t)
	dotenvValue := "dotenv-Value-Xy12345678"
	dbPassword := "db-Pass-Qw98765432"
	registerDotenv([]byte("APP_KEY=" + dotenvValue + "\nEMPTY=\n"))
	scrub.Default.Add(dbPassword)
	secrets := []string{f.env["BB_SECRET_KEY"], f.env["BB_WEBHOOK_SECRET"], f.env["BB_REPOSITORY_PASSWORD"], dotenvValue, dbPassword, "presigned-Sig-ABCDEF"}

	r := f.runner(t, "backup")
	if err := r.Begin(context.Background()); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(secrets[:5], " ") // the presigned signature only ever appears inside its URL
	// A tool's stderr.
	tw := logx.Tool("restic")
	tw.Write([]byte("Fatal: " + all + "\nAWS_SECRET_ACCESS_KEY=" + f.env["BB_SECRET_KEY"] + "\nGET https://x.example/a?X-Amz-Signature=presigned-Sig-ABCDEF failed\n"))
	tw.Close()
	// Our own log, with secrets as attributes.
	r.log().Error("something failed", "detail", all, "dsn", "postgres://u:"+dbPassword+"@h/db")
	// Error messages in reports.
	items := []contract.ItemResult{{ID: "01m50050fz9g3ap6az4zajqk2m", Kind: "database", Name: "db", Status: "failed",
		SnapshotIDs: map[string]string{}, StartedAt: r.Started, FinishedAt: r.Started,
		Error: cerr(contract.ErrDumpFailed, errors.New("pg_dump: connection to postgres://app:"+dbPassword+"@db failed; "+all))}}
	fin := contract.RunFinished{Command: "backup", Status: contract.StatusFailed, StartedAt: r.Started, Items: items,
		Error: cerr(contract.ErrInternal, errors.New("key "+f.env["BB_REPOSITORY_PASSWORD"]))}
	r.Finish(context.Background(), fin, nil, nil)
	r.ReportRefused(context.Background(), &Refused{Reason: "overlap", Err: errors.New(all)})

	var everything bytes.Buffer
	everything.Write(f.log.Bytes())
	for _, b := range f.hook.bodies {
		everything.Write(b)
	}
	for _, k := range f.s3.Keys("state") {
		everything.Write(f.s3.Object("state", k))
	}
	if everything.Len() < 500 {
		t.Fatal("captured too little to mean anything")
	}
	for _, s := range secrets {
		if bytes.Contains(everything.Bytes(), []byte(s)) {
			t.Errorf("secret %q leaked:\n%s", s, everything.String())
		}
	}
	validateReports(t, f.hook)
}

func TestDiffDotenv(t *testing.T) {
	cur := []byte("APP_KEY=one\nDB_PASSWORD=pw\n# comment\nexport ONLY_NOW=\"x\"\nSAME=1\n")
	snap := []byte("APP_KEY=two\nSAME='1'\nONLY_THEN=y\n1BAD=z\n")
	d := DiffDotenv(cur, snap)
	if strings.Join(d.Added, ",") != "ONLY_THEN" || strings.Join(d.Removed, ",") != "DB_PASSWORD,ONLY_NOW" || strings.Join(d.Changed, ",") != "APP_KEY" || d.Applied {
		t.Fatalf("%+v", d)
	}
	b, _ := json.Marshal(d)
	for _, v := range []string{"one", "two", "pw"} {
		if strings.Contains(string(b), `"`+v+`"`) {
			t.Fatalf("a value reached the diff: %s", b)
		}
	}
}

func TestMergeDotenv(t *testing.T) {
	cur := []byte("# app\nAPP_KEY=now\nKEEP=today\nGONE_LATER=x\nCHOSEN_ABSENT=y\n")
	snap := []byte("APP_KEY=then\nKEEP=old\nONLY_THEN=z\n")
	got := string(MergeDotenv(cur, snap, []string{"APP_KEY", "ONLY_THEN", "CHOSEN_ABSENT"}))
	want := "# app\nAPP_KEY=then\nKEEP=today\nGONE_LATER=x\nONLY_THEN=z\n"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if got := string(MergeDotenv(cur, snap, []string{})); got != string(cur) {
		t.Fatalf("no names must keep today's dotenv, got:\n%s", got)
	}
}

// The blank first version of the runner key secret means "no key yet";
// the secret's id comes from BB_RUNNER_KEY_SECRET_ID, never from a search.
func TestRunnerKeyFromEnvironment(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct{ file, want string }{
		{"", ""},
		{"\n", ""},
		{"too-short-for-a-key", ""},
		{"  RunnerKey/Abc+def0123456789XYZabc=\n", "RunnerKey/Abc+def0123456789XYZabc="},
	} {
		os.WriteFile(filepath.Join(f.env["BB_DEV_SECRETS_DIR"], "repository"), []byte(c.file), 0o600)
		env, err := LoadEnv(func(k string) string { return f.env[k] })
		if err != nil || env.RepositoryPassword != c.want {
			t.Errorf("mounted %q: password %q (%v), want %q", c.file, env.RepositoryPassword, err, c.want)
		}
	}
	r := f.runner(t, "backup")
	if _, err := r.runnerKeySecretID(); err == nil || !strings.Contains(err.Error(), "BB_RUNNER_KEY_SECRET_ID") {
		t.Fatalf("without the id: %v", err)
	}
	f.env["BB_RUNNER_KEY_SECRET_ID"] = " 4f5c2a1e-0000-4000-8000-000000000001 "
	r = f.runner(t, "backup")
	if id, err := r.runnerKeySecretID(); err != nil || id != "4f5c2a1e-0000-4000-8000-000000000001" {
		t.Fatalf("id %q %v", id, err)
	}
}

// databases "all" (BL-398): every database but the system ones and those left out, sorted, once.
func TestBackupDatabaseNames(t *testing.T) {
	got := BackupDatabaseNames([]string{"tenant_b", "rdb", "postgres", "app", "tenant_a", "scratch", "", "app", "template1", "_rdb"}, []string{"scratch"})
	if strings.Join(got, ",") != "app,tenant_a,tenant_b" {
		t.Fatalf("got %v", got)
	}
}

// A restore of an item with databases "all" names its database; any other item must not.
func TestOfDatabase(t *testing.T) {
	one := restic.Snapshot{ID: "1", Tags: []string{"item:x", "part:data", "db:app"}}
	two := restic.Snapshot{ID: "2", Tags: []string{"item:x", "part:data", "db:tenant"}}
	plain := restic.Snapshot{ID: "3", Tags: []string{"item:y", "part:data"}}
	if got, err := ofDatabase([]restic.Snapshot{one, two}, "tenant"); err != nil || len(got) != 1 || got[0].ID != "2" {
		t.Fatalf("named: %v %v", got, err)
	}
	if _, err := ofDatabase([]restic.Snapshot{one, two}, ""); err == nil {
		t.Fatal("an item with every database restored without a name")
	}
	if _, err := ofDatabase([]restic.Snapshot{one, two}, "gone"); err == nil {
		t.Fatal("a database the point does not hold was restored")
	}
	if got, err := ofDatabase([]restic.Snapshot{plain}, ""); err != nil || len(got) != 1 {
		t.Fatalf("plain: %v %v", got, err)
	}
	if _, err := ofDatabase([]restic.Snapshot{plain}, "app"); err == nil {
		t.Fatal("a database named for an item that holds one")
	}
}
