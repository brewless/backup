//go:build integration

package integration

import (
	"os"
	"strings"
	"testing"

	"github.com/brewless/backup/internal/contract"
)

// Every database of a Managed Database instance (BL-398): each logical
// database is its own export under db/<item>/<database>, tagged db:<name>,
// reported one by one; a restore names the database and restores that one
// only; the system databases and the ones left out stay out.
func TestAllDatabasesOfAnInstance(t *testing.T) {
	pg := pgServers(t)[len(pgServers(t))-1]
	e := newEnv(t)
	central := makePGSource(t, pg.host, 300)
	tenant := makePGSource(t, pg.host, 120)
	left := makePGSource(t, pg.host, 10)
	it := contract.Item{ID: ulid(), Kind: "database", Name: "app-instance", Region: "fr-par", ExternalID: "inst-" + randHex(4),
		Engine: "postgresql", Method: "dump", Database: central, Credentials: "secret", Databases: "all", ExcludeDatabases: []string{left}}
	e.api.instanceDatabases[it.ExternalID] = []string{"rdb", "postgres", tenant, central, left}
	e.dbSecret(it.ID, map[string]any{"user": "postgres", "password": os.Getenv("BB_IT_PG_PASSWORD"), "host": pg.host, "port": 5432, "sslmode": "disable"})
	e.plan.Items = []contract.Item{it}
	e.plan.Secrets = false
	e.password = "runner-key-" + randHex(16)
	e.vars["BB_REPOSITORY_PASSWORD"] = e.password
	e.vars["BB_DEV_WEBHOOK_DELAYS"] = "100ms,100ms"
	e.writeEnvSnapshot("", 1)
	p := e.destination("primary", "", 0)
	e.writePlan()

	if r := e.run("backup"); r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.stdout)
	}
	item := finishedItem(t, e, "database")
	dbs, _ := item["databases"].([]any)
	if item["status"] != "successful" || len(dbs) != 2 {
		t.Fatalf("item: %v", item)
	}
	names := []string{}
	for _, d := range dbs {
		names = append(names, d.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != strings.Join(sortedPair(central, tenant), ",") {
		t.Fatalf("databases backed up: %v", names)
	}
	if got := e.snapshots(p, "item:"+it.ID, "db:"+tenant, "part:data"); len(got) != 1 {
		t.Fatalf("snapshots of %s: %d", tenant, len(got))
	}
	if got := e.snapshots(p, "item:"+it.ID, "db:"+left); len(got) != 0 {
		t.Fatalf("a database left out was backed up")
	}

	run := e.status().Last.RunID
	target := "t_" + randHex(4)
	psql(t, pg.host, "postgres", "create database "+target)
	tid := ulid()
	e.dbSecret(tid, map[string]any{"user": "postgres", "password": os.Getenv("BB_IT_PG_PASSWORD"), "host": pg.host, "port": 5432, "sslmode": "disable"})
	tgt := map[string]any{"id": tid, "kind": "managed_database", "name": target, "credentials": "secret", "database": target}

	// Without the database named, the runner does not guess.
	req := e.request("restore", map[string]any{"restore": map[string]any{"point": "run:" + run, "destination": p.ID, "item": it.ID, "paths": []string{}, "target": tgt, "overwrite": false}})
	if r := e.run("run", "restore", "--request", req); r.code == 0 {
		t.Fatal("a restore without the database named succeeded")
	}

	req = e.request("restore", map[string]any{"restore": map[string]any{"point": "run:" + run, "destination": p.ID, "item": it.ID, "database": tenant, "paths": []string{}, "target": tgt, "overwrite": false}})
	if r := e.run("run", "restore", "--request", req); r.code != 0 {
		t.Fatalf("restore exit %d\n%s", r.code, r.stdout)
	}
	if a, b := pgChecksum(t, pg.host, target), pgChecksum(t, pg.host, tenant); a != b {
		t.Fatal("the restored database differs from its source")
	}
}

func sortedPair(a, b string) []string {
	if a < b {
		return []string{a, b}
	}
	return []string{b, a}
}
