//go:build integration

// Package integration runs the runner binary against MinIO, PostgreSQL
// 15–18 (pgvector) and MariaDB 11. Start it with scripts/it.sh, which sets
// the BB_IT_* variables. The fake Scaleway API (backups, export, Secret
// Manager, IAM) and the webhook receiver run inside the test process.
package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/contract/schematest"
	"github.com/brewless/backup/internal/s3"
	"github.com/brewless/backup/internal/webhook"
)

var (
	binOnce sync.Once
	binPath string
	binErr  error
)

// binary builds the runner once per test process.
func binary(t *testing.T) string {
	t.Helper()
	binOnce.Do(func() {
		dir, _ := os.MkdirTemp("", "bbit-bin")
		binPath = filepath.Join(dir, "brewless-backup")
		out, err := exec.Command("go", "build", "-o", binPath, "../../cmd/brewless-backup").CombinedOutput()
		if err != nil {
			binErr = fmt.Errorf("%v: %s", err, out)
		}
	})
	if binErr != nil {
		t.Fatal(binErr)
	}
	return binPath
}

func need(t *testing.T, vars ...string) {
	t.Helper()
	for _, v := range vars {
		if os.Getenv(v) == "" {
			t.Skipf("%s not set: run scripts/it.sh", v)
		}
	}
}

// ulid makes a random lower-case ULID-shaped id.
func ulid() string {
	const alphabet = "0123456789abcdefghjkmnpqrstvwxyz"
	b := make([]byte, 26)
	rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%32]
	}
	b[0] = '0'
	return string(b)
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// ---- S3 (MinIO) ----

func admin(t *testing.T) *s3.Client {
	need(t, "BB_IT_S3")
	return s3.New(os.Getenv("BB_IT_S3"), "fr-par", os.Getenv("BB_IT_S3_ACCESS"), os.Getenv("BB_IT_S3_SECRET"), true)
}

// bucket makes a bucket; lock is "", "governance" or "compliance".
func bucket(t *testing.T, name, lock string, days int) {
	t.Helper()
	c := admin(t)
	ctx := context.Background()
	if err := c.CreateBucket(ctx, name, lock != ""); err != nil {
		t.Fatalf("create bucket %s: %v", name, err)
	}
	if lock != "" {
		if err := c.PutObjectLock(ctx, name, lock, days); err != nil {
			t.Fatalf("object lock on %s: %v", name, err)
		}
	} else if err := c.PutVersioning(ctx, name); err != nil {
		t.Fatalf("versioning on %s: %v", name, err)
	}
}

// ---- webhook ----

type receiver struct {
	*httptest.Server
	secret string
	mu     sync.Mutex
	bodies [][]byte
	down   bool
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{secret: "whsec-" + randHex(16)}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.down {
			w.WriteHeader(503)
			return
		}
		if err := webhook.Verify(r.secret, req.Header.Get("X-Brewless-Timestamp"), req.Header.Get("X-Brewless-Signature"), b, time.Now()); err != nil {
			t.Errorf("webhook: %v", err)
			w.WriteHeader(401)
			return
		}
		if err := schematest.Validate("report", b); err != nil {
			t.Errorf("report does not match the schema: %v\n%s", err, b)
		}
		r.bodies = append(r.bodies, b)
		w.WriteHeader(204)
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *receiver) find(event string) []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []map[string]any
	for _, b := range r.bodies {
		var m map[string]any
		json.Unmarshal(b, &m)
		if m["event"] == event {
			out = append(out, m)
		}
	}
	return out
}

// reset forgets the reports received so far.
func (r *receiver) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bodies = nil
}

func (r *receiver) all() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(bytes.Join(r.bodies, []byte("\n")))
}

// ---- fake Scaleway API ----

type fakeAPI struct {
	*httptest.Server
	mu       sync.Mutex
	secrets  map[string][][]byte // id → versions
	names    map[string]string   // name → id
	backups  map[string][]map[string]any
	exportOK bool
	// exportDenied answers the export of a native backup with 403, as Scaleway does a read-only role.
	exportDenied bool
	files        map[string][]byte // download path → content
	logs         []string          // Object Storage log lines Cockpit's Loki answers with (change feed)
	// databases are Serverless SQL Databases by id: their endpoint, as the API names it.
	databases map[string]string
	// instanceDatabases are the logical databases of a Managed Database instance by id (BL-398).
	instanceDatabases map[string][]string
}

func newAPI(t *testing.T) *fakeAPI {
	a := &fakeAPI{secrets: map[string][][]byte{}, names: map[string]string{}, backups: map[string][]map[string]any{}, files: map[string][]byte{}, databases: map[string]string{}, instanceDatabases: map[string][]string{}, exportOK: true}
	mux := http.NewServeMux()
	// Cockpit: the logs data source and its Loki, for the change feed (BL-403).
	mux.HandleFunc("/cockpit/v1/regions/{region}/data-sources", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"data_sources": []map[string]string{{"type": "logs", "url": a.URL + "/loki/" + r.PathValue("region")}}})
	})
	mux.HandleFunc("/loki/{region}/loki/api/v1/query_range", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		values := [][2]string{}
		for i, l := range a.logs {
			values = append(values, [2]string{fmt.Sprint(time.Now().Add(-time.Minute).UnixNano() + int64(i)), l})
		}
		json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "streams", "result": []any{map[string]any{"stream": map[string]string{}, "values": values}}}})
	})
	mux.HandleFunc("GET /rdb/v1/regions/{region}/instances/{id}/databases", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		names := a.instanceDatabases[r.PathValue("id")]
		a.mu.Unlock()
		rows := []map[string]any{}
		for _, n := range names {
			rows = append(rows, map[string]any{"name": n})
		}
		json.NewEncoder(w).Encode(map[string]any{"databases": rows, "total_count": len(rows)})
	})
	// Listing secrets is refused, as Scaleway does under the runner's
	// Secret Manager condition (a list names no secret; pilot, 2 December
	// 2026): the runner reaches its key and the key's copy by id only.
	mux.HandleFunc("/secret-manager/v1beta1/regions/{region}/secrets", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]any{"type": "permissions_denied", "message": "insufficient permissions"})
	})
	mux.HandleFunc("/secret-manager/v1beta1/regions/{region}/secrets/{id}/versions", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		var in struct{ Data string }
		json.NewDecoder(r.Body).Decode(&in)
		d, _ := base64.StdEncoding.DecodeString(in.Data)
		id := r.PathValue("id")
		a.secrets[id] = append(a.secrets[id], d)
		json.NewEncoder(w).Encode(map[string]any{"revision": len(a.secrets[id])})
	})
	mux.HandleFunc("/secret-manager/v1beta1/regions/{region}/secrets/{id}/versions/{rev}/access", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		vs := a.secrets[r.PathValue("id")]
		rev := r.PathValue("rev")
		var d []byte
		var n int
		if rev == "latest" {
			n = len(vs)
		} else {
			fmt.Sscanf(rev, "%d", &n)
		}
		if n >= 1 && n <= len(vs) {
			d = vs[n-1]
		}
		if d == nil {
			w.WriteHeader(404)
			fmt.Fprint(w, `{"message":"not found","type":"not_found"}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": base64.StdEncoding.EncodeToString(d), "revision": n})
	})
	mux.HandleFunc("/serverless-sqldb/v1alpha1/regions/{region}/backups", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"backups": a.backups[r.URL.Query().Get("database_id")]})
	})
	exportOrGet := func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		id := r.PathValue("id")
		for _, list := range a.backups {
			for _, b := range list {
				if b["id"] == id {
					out := map[string]any{}
					for k, v := range b {
						out[k] = v
					}
					if a.exportOK {
						out["download_url"] = a.URL + "/download/" + id + "?X-Amz-Signature=presigned" + randHex(8)
					}
					json.NewEncoder(w).Encode(out)
					return
				}
			}
		}
		w.WriteHeader(404)
	}
	mux.HandleFunc("POST /serverless-sqldb/v1alpha1/regions/{region}/backups/{id}/export", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		denied := a.exportDenied
		a.mu.Unlock()
		if denied {
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]any{"type": "permissions_denied", "message": "insufficient permissions"})
			return
		}
		exportOrGet(w, r)
	})
	mux.HandleFunc("GET /serverless-sqldb/v1alpha1/regions/{region}/backups/{id}", exportOrGet)
	mux.HandleFunc("/download/{id}", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		b := a.files[r.PathValue("id")]
		a.mu.Unlock()
		w.Write(b)
	})
	mux.HandleFunc("GET /serverless-sqldb/v1alpha1/regions/{region}/databases/{id}", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		ep, ok := a.databases[r.PathValue("id")]
		if !ok {
			w.WriteHeader(404)
			fmt.Fprint(w, `{"message":"not found","type":"not_found"}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"id": r.PathValue("id"), "status": "ready", "endpoint": ep})
	})
	mux.HandleFunc("/iam/v1alpha1/api-keys/{key}", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"access_key": r.PathValue("key"), "application_id": "11111111-1111-4111-8111-111111111111"})
	})
	a.Server = httptest.NewServer(mux)
	t.Cleanup(a.Close)
	return a
}

func (a *fakeAPI) secret(name string, data []byte) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := "0000" + randHex(14)
	a.names[name] = id
	if data != nil {
		a.secrets[id] = [][]byte{data}
	}
	return id
}

// secretIn makes a secret that FindSecret finds in one region only.
func (a *fakeAPI) secretIn(region, name string, data []byte) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := "0000" + randHex(14)
	a.names[region+"|"+name] = id
	if data != nil {
		a.secrets[id] = [][]byte{data}
	}
	return id
}

// versions counts the versions of a secret.
func (a *fakeAPI) versions(id string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.secrets[id])
}

func (a *fakeAPI) latest(id string) []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	vs := a.secrets[id]
	if len(vs) == 0 {
		return nil
	}
	return vs[len(vs)-1]
}

// ---- an environment under test ----

type env struct {
	t        *testing.T
	id       string
	state    string
	hook     *receiver
	api      *fakeAPI
	secrets  string // BB_DEV_SECRETS_DIR
	work     string
	plan     *contract.Plan
	vars     map[string]string
	password string
}

func newEnv(t *testing.T) *env {
	need(t, "BB_IT_S3")
	e := &env{t: t, id: ulid(), hook: newReceiver(t), api: newAPI(t), secrets: t.TempDir(), work: t.TempDir()}
	e.state = "state-" + randHex(4)
	bucket(t, e.state, "", 0)
	os.MkdirAll(filepath.Join(e.secrets, "db"), 0o700)
	e.plan = &contract.Plan{
		Version: 1, Organisation: "it", Environment: e.id, Application: "app", EnvironmentSlug: "production",
		Region: "fr-par", WrittenAt: time.Now().UTC().Truncate(time.Second), Enabled: true, Timezone: "Europe/Amsterdam",
		Schedule: contract.Schedule{Kind: "daily", At: "03:30"}, Retention: contract.Retention{Last: 3, Daily: 30},
		Secrets: true, Items: []contract.Item{}, Excluded: []contract.Skipped{}, Unsupported: []contract.Skipped{},
		Limits: contract.Limits{RunSeconds: 3600, CheckSubsetPercent: 5, FullCheckDay: 1},
	}
	e.vars = map[string]string{
		"BB_ORGANISATION": "it", "BB_ENVIRONMENT": e.id, "BB_REGION": "fr-par", "BB_PROJECT_ID": "proj",
		"BB_STATE_BUCKET": e.state, "BB_STATE_REGION": "fr-par", "BB_STATE_PREFIX": e.id + "/",
		"BB_ACCESS_KEY": os.Getenv("BB_IT_S3_ACCESS"), "BB_SECRET_KEY": os.Getenv("BB_IT_S3_SECRET"),
		"BB_WEBHOOK_URL": e.hook.URL, "BB_WEBHOOK_SECRET": e.hook.secret,
		"BB_DEV_S3_ENDPOINT": os.Getenv("BB_IT_S3"), "BB_DEV_SCW_API": e.api.URL,
		"BB_DEV_SECRETS_DIR": e.secrets, "BB_DEV_WORK_DIR": e.work,
	}
	return e
}

// destination adds a destination bucket to the plan.
func (e *env) destination(role, lock string, days int) contract.Destination {
	name := "dest-" + randHex(4)
	bucket(e.t, name, lock, days)
	d := contract.Destination{ID: ulid(), Role: role, Kind: "s3", Region: "fr-par", Endpoint: os.Getenv("BB_IT_S3"),
		Bucket: name, Prefix: "repo", PathStyle: true}
	if lock != "" {
		d.Lock = &contract.Lock{Mode: lock, Days: days}
	}
	if role == "secondary" {
		d.Retention = &contract.Retention{Last: 3, Monthly: 12}
	}
	e.vars["BB_DEST_"+strings.ToUpper(d.ID)+"_ACCESS_KEY"] = os.Getenv("BB_IT_S3_ACCESS")
	e.vars["BB_DEST_"+strings.ToUpper(d.ID)+"_SECRET_KEY"] = os.Getenv("BB_IT_S3_SECRET")
	e.plan.Destinations = append(e.plan.Destinations, d)
	return d
}

func (e *env) writePlan() {
	e.t.Helper()
	b, _ := json.Marshal(e.plan)
	// A bucket's empty exclude list is dropped by omitempty; the schema wants it.
	var m map[string]any
	json.Unmarshal(b, &m)
	for _, it := range m["items"].([]any) {
		item := it.(map[string]any)
		if item["kind"] == "bucket" && item["exclude"] == nil {
			item["exclude"] = []string{}
		}
	}
	b, _ = json.MarshalIndent(m, "", "  ")
	if err := schematest.Validate("plan", []byte(strings.ReplaceAll(string(b), `"http://`, `"https://`))); err != nil {
		e.t.Fatalf("test plan is not a valid plan: %v\n%s", err, b)
	}
	if _, err := admin(e.t).Put(context.Background(), e.state, e.id+"/plan.json", b, nil); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) writeEnvSnapshot(secretID string, revision int) {
	snap := map[string]any{
		"version": 1, "environment": e.id, "written_at": time.Now().UTC().Format(time.RFC3339), "trigger": "release",
		"manifest": "organisation: it\napplication: app\n", "manifest_hash": "sha256:" + strings.Repeat("ab", 32),
		"settings": map[string]any{"region": "fr-par", "framework": "laravel"}, "resources": []any{},
		"release": map[string]any{"id": ulid(), "git_sha": "40f13e10683f", "image": "rg.fr-par.scw.cloud/x/app@sha256:" + strings.Repeat("cd", 32)},
		"dns":     []any{}, "edge": nil,
		"secret": map[string]any{"id": secretID, "name": "app-production-env", "revision": revision, "keys": []string{"APP_KEY", "DB_PASSWORD"}},
	}
	b, _ := json.Marshal(snap)
	if err := schematest.Validate("env-snapshot", b); err != nil {
		e.t.Fatal(err)
	}
	admin(e.t).Put(context.Background(), e.state, e.id+"/env-snapshot.json", b, nil)
}

func (e *env) dbSecret(id string, c map[string]any) {
	b, _ := json.Marshal(c)
	os.WriteFile(filepath.Join(e.secrets, "db", id), b, 0o600)
}

// dbCreds reads a database secret back, to restore it after a test broke it.
func (e *env) dbCreds(id string) map[string]any {
	var c map[string]any
	b, _ := os.ReadFile(filepath.Join(e.secrets, "db", id))
	json.Unmarshal(b, &c)
	return c
}

// pruneToday makes today maintain's weekly day, so it prunes.
func (e *env) pruneToday() {
	e.vars["BB_DEV_PRUNE_WEEKDAY"] = fmt.Sprint(int(time.Now().In(mustLoc(e.plan.Timezone)).Weekday()))
}

type result struct {
	code   int
	stdout string
	dur    time.Duration
}

// run runs the binary with the environment.
func (e *env) run(args ...string) result {
	e.t.Helper()
	cmd := exec.Command(binary(e.t), args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + e.work, "TMPDIR=" + e.work}
	for k, v := range e.vars {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	start := time.Now()
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		e.t.Fatal(err)
	}
	return result{code: code, stdout: out.String(), dur: time.Since(start)}
}

func (e *env) stateJSON(key string, v any) []byte {
	e.t.Helper()
	b, _, err := admin(e.t).GetBytes(context.Background(), e.state, e.id+"/"+key)
	if err != nil {
		e.t.Fatalf("%s: %v", key, err)
	}
	if v != nil {
		json.Unmarshal(b, v)
	}
	return b
}

func (e *env) status() *contract.Status {
	var st contract.Status
	b := e.stateJSON("status.json", &st)
	if err := schematest.Validate("status", b); err != nil {
		e.t.Fatalf("status.json: %v\n%s", err, b)
	}
	return &st
}

// restic runs restic against a destination with the given password.
func (e *env) restic(d contract.Destination, password string, args ...string) ([]byte, error) {
	cmd := exec.Command("restic", append([]string{"-o", "s3.bucket-lookup=path", "--no-cache"}, args...)...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + e.work,
		"RESTIC_REPOSITORY=s3:" + d.Endpoint + "/" + d.Bucket + "/" + d.Prefix, "RESTIC_PASSWORD=" + password,
		"AWS_ACCESS_KEY_ID=" + os.Getenv("BB_IT_S3_ACCESS"), "AWS_SECRET_ACCESS_KEY=" + os.Getenv("BB_IT_S3_SECRET")}
	return cmd.Output()
}

func (e *env) snapshots(d contract.Destination, tags ...string) []map[string]any {
	e.t.Helper()
	args := []string{"snapshots", "--json"}
	if len(tags) > 0 {
		args = append(args, "--tag", strings.Join(tags, ","))
	}
	out, err := e.restic(d, e.password, args...)
	if err != nil {
		e.t.Fatalf("restic snapshots: %v", err)
	}
	var s []map[string]any
	json.Unmarshal(out, &s)
	return s
}

func (e *env) request(kind string, body map[string]any) string {
	id := ulid()
	req := map[string]any{"version": 1, "id": id, "environment": e.id, "kind": kind,
		"written_at": time.Now().UTC().Format(time.RFC3339), "expires_at": time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339)}
	for k, v := range body {
		req[k] = v
	}
	b, _ := json.Marshal(req)
	// MinIO speaks plain http; the schema asks https of an endpoint.
	if err := schematest.Validate("request", []byte(strings.ReplaceAll(string(b), `"http://`, `"https://`))); err != nil {
		e.t.Fatalf("test request invalid: %v\n%s", err, b)
	}
	admin(e.t).Put(context.Background(), e.state, e.id+"/requests/"+id+".json", b, nil)
	return id
}

// ---- databases ----

type pgServer struct{ host, version string }

func pgServers(t *testing.T) []pgServer {
	need(t, "BB_IT_PG")
	var out []pgServer
	for _, f := range strings.Fields(os.Getenv("BB_IT_PG")) {
		h, v, _ := strings.Cut(f, ":")
		out = append(out, pgServer{h, v})
	}
	return out
}

func psql(t *testing.T, host, db, sql string) string {
	t.Helper()
	cmd := exec.Command("psql", "-X", "-At", "-v", "ON_ERROR_STOP=1", "-h", host, "-U", "postgres", "-d", db, "-c", sql)
	cmd.Env = append(os.Environ(), "PGPASSWORD="+os.Getenv("BB_IT_PG_PASSWORD"), "PGSSLMODE=disable")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("psql %s: %v: %s", sql, err, out)
	}
	return strings.TrimSpace(string(out))
}

func mariadb(t *testing.T, db, sql string) string {
	t.Helper()
	need(t, "BB_IT_MARIADB")
	cmd := exec.Command("mariadb", "-h", os.Getenv("BB_IT_MARIADB"), "-u", "root", "-N", "-B", "-e", sql, db)
	cmd.Env = append(os.Environ(), "MYSQL_PWD="+os.Getenv("BB_IT_MARIADB_PASSWORD"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("mariadb %s: %v: %s", sql, err, out)
	}
	return strings.TrimSpace(string(out))
}

// checksum is a per-table fingerprint: row count and an md5 of all rows in order.
func pgChecksum(t *testing.T, host, db string) string {
	tables := psql(t, host, db, `select string_agg(quote_ident(schemaname)||'.'||quote_ident(tablename), E'\n' order by 1) from pg_tables where schemaname not in ('pg_catalog','information_schema')`)
	var parts []string
	for _, tb := range strings.Split(tables, "\n") {
		parts = append(parts, tb+"="+psql(t, host, db, fmt.Sprintf(`select count(*)||':'||coalesce(md5(string_agg(t::text, '|' order by t::text)),'') from %s t`, tb)))
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

// measurement appends a JSON line to BB_IT_RESULTS.
func measurement(t *testing.T, v map[string]any) {
	v["at"] = time.Now().UTC().Format(time.RFC3339)
	b, _ := json.Marshal(v)
	t.Logf("MEASUREMENT %s", b)
	if p := os.Getenv("BB_IT_RESULTS"); p != "" {
		os.MkdirAll(filepath.Dir(p), 0o755)
		f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err == nil {
			f.Write(append(b, '\n'))
			f.Close()
		}
	}
}
