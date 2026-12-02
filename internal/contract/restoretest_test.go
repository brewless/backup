package contract_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/contract/schematest"
)

const exampleEnvironment = "01m4zwek75be66z5a1xnm9v2e1"

func restoreTestExample(t *testing.T) map[string]any {
	t.Helper()
	b, err := schematest.ReadExample("request-restore-test.json")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestParseRestoreTest(t *testing.T) {
	b, _ := schematest.ReadExample("request-restore-test.json")
	r, err := contract.ParseRequest(b, exampleEnvironment, contract.RequestRestoreTest)
	if err != nil {
		t.Fatal(err)
	}
	rt := r.RestoreTest
	if rt == nil || len(rt.Databases) != 1 || len(rt.Buckets) != 1 || rt.Databases[0].ExpectTables[0] != "migrations" || rt.Buckets[0].Sample != 20 {
		t.Fatalf("%+v", rt)
	}
	// A round trip through the Go type still validates.
	if err := schematest.Validate("request", r); err != nil {
		t.Fatal(err)
	}
}

// The runner refuses what the schema refuses, also when nobody validated it.
func TestCheckRestoreTestRefuses(t *testing.T) {
	db := func(m map[string]any) map[string]any {
		return m["restore_test"].(map[string]any)["databases"].([]any)[0].(map[string]any)
	}
	bk := func(m map[string]any) map[string]any {
		return m["restore_test"].(map[string]any)["buckets"].([]any)[0].(map[string]any)
	}
	cases := map[string]func(m map[string]any){
		"environment credentials": func(m map[string]any) {
			tg := db(m)["target"].(map[string]any)
			tg["credentials"], tg["secret"] = "environment", "5a6b7c8d"
		},
		"managed target":      func(m map[string]any) { db(m)["target"].(map[string]any)["kind"] = "managed_database" },
		"own database name":   func(m map[string]any) { db(m)["target"].(map[string]any)["name"] = "privasearch-production" },
		"no external id":      func(m map[string]any) { delete(db(m)["target"].(map[string]any), "external_id") },
		"sample 0":            func(m map[string]any) { bk(m)["sample"] = 0 },
		"sample 101":          func(m map[string]any) { bk(m)["sample"] = 101 },
		"tolerance above 100": func(m map[string]any) { db(m)["row_tolerance_percent"] = 101 },
		"negative minimum":    func(m map[string]any) { db(m)["row_minimum"] = -1 },
		"no items": func(m map[string]any) {
			rt := m["restore_test"].(map[string]any)
			rt["databases"], rt["buckets"] = []any{}, []any{}
		},
		"bad point": func(m map[string]any) { m["restore_test"].(map[string]any)["point"] = "latest" },
		"no body":   func(m map[string]any) { delete(m, "restore_test") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			m := restoreTestExample(t)
			mutate(m)
			b, _ := json.Marshal(m)
			if _, err := contract.ParseRequest(b, exampleEnvironment, contract.RequestRestoreTest); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	// A restore-test body is no restore.
	b, _ := json.Marshal(restoreTestExample(t))
	if _, err := contract.ParseRequest(b, exampleEnvironment, contract.RequestRestore); err == nil || !strings.Contains(err.Error(), "restore-test request") {
		t.Fatalf("kind: %v", err)
	}
}
