//go:build integration

package integration

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/brewless/backup/internal/contract"
)

// A role that may read a Serverless SQL database but not export the
// provider's backup of it (ServerlessSQLDatabaseReadOnly): the runner dumps
// the database directly instead of failing it with source_denied (bouwbaas
// staging, 3 December 2026).
func TestNativeExportRefusedFallsBackToDump(t *testing.T) {
	need(t, "BB_IT_S3", "BB_IT_PG")
	pg := pgServers(t)[0]
	e := newEnv(t)
	src := makePGSource(t, pg.host, 50)
	psql(t, pg.host, "postgres", fmt.Sprintf(`do $$ begin if not exists (select from pg_roles where rolname = '%[1]s') then create role "%[1]s" login superuser; end if; end $$; alter role "%[1]s" password '%[2]s'`,
		iamPrincipal, strings.ReplaceAll(os.Getenv("BB_IT_S3_SECRET"), "'", "''")))
	e.vars["BB_DEV_DB_SSLMODE"] = "disable"

	id := "sdb-" + randHex(6)
	it := contract.Item{ID: ulid(), Kind: "serverless_database", Name: "sdb", Region: "fr-par", ExternalID: id, Engine: "postgresql", Method: "native_export", Database: src, Credentials: "iam"}
	e.api.mu.Lock()
	e.api.backups[id] = []map[string]any{{"id": "b-" + randHex(4), "status": "ready", "created_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), "database_id": id}}
	e.api.databases[id] = "postgres://" + pg.host + ":5432/" + src + "?sslmode=disable"
	e.api.exportDenied = true
	e.api.mu.Unlock()

	e.plan.Items = []contract.Item{it}
	e.plan.Secrets = false
	e.password = "runner-key-" + randHex(16)
	e.vars["BB_REPOSITORY_PASSWORD"] = e.password
	e.vars["BB_DEV_WEBHOOK_DELAYS"] = "100ms,100ms"
	e.writeEnvSnapshot("", 1)
	e.destination("primary", "", 0)
	e.writePlan()

	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.stdout)
	}
	fin := e.hook.find("run.finished")
	if len(fin) == 0 {
		t.Fatalf("no run.finished:\n%s", e.hook.all())
	}
	items := fin[len(fin)-1]["data"].(map[string]any)["items"].([]any)
	got := items[0].(map[string]any)
	if got["status"] != "successful" || got["fallback"] != "dump" {
		t.Fatalf("want a successful item with fallback dump, got %v", got)
	}
}
