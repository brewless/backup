package contract_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/contract/schematest"
)

func schemaFor(file string) string {
	switch {
	case strings.HasPrefix(file, "plan"):
		return "plan"
	case strings.HasPrefix(file, "env-snapshot"):
		return "env-snapshot"
	case strings.HasPrefix(file, "status"):
		return "status"
	case strings.HasPrefix(file, "report"):
		return "report"
	case strings.HasPrefix(file, "request"):
		return "request"
	case strings.HasPrefix(file, "recovery"):
		return "recovery"
	}
	return ""
}

// The copied examples are what the contract says they are: valid ones
// pass, invalid ones are refused. This keeps the copy in this repository
// honest against brewless/app.
func TestExamples(t *testing.T) {
	dir := filepath.Join(schematest.Dir(), "examples")
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(files) < 8 {
		t.Fatalf("expected the contract's examples, found %d", len(files))
	}
	for _, f := range files {
		name := filepath.Base(f)
		b, _ := os.ReadFile(f)
		if err := schematest.Validate(schemaFor(name), b); err != nil {
			t.Errorf("%s should be valid: %v", name, err)
		}
	}
	invalid, _ := filepath.Glob(filepath.Join(dir, "invalid", "*.json"))
	if len(invalid) < 6 {
		t.Fatalf("expected the invalid examples, found %d", len(invalid))
	}
	for _, f := range invalid {
		name := filepath.Base(f)
		b, _ := os.ReadFile(f)
		if err := schematest.Validate(schemaFor(name), b); err == nil {
			t.Errorf("%s should be refused", name)
		}
	}
}

// The Go types read every valid example without losing required fields:
// encoding a decoded document still validates.
func TestRoundTrip(t *testing.T) {
	cases := map[string]any{
		"plan.json":                 &contract.Plan{},
		"status.json":               &contract.Status{},
		"request-restore.json":      &contract.Request{},
		"request-recovery-key.json": &contract.Request{},
		"recovery.json":             &contract.Recovery{},
	}
	for file, v := range cases {
		b, err := schematest.ReadExample(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, v); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if err := schematest.Validate(schemaFor(file), v); err != nil {
			t.Errorf("%s after a round trip through the Go types: %v", file, err)
		}
	}
}

func TestParsePlan(t *testing.T) {
	b, _ := schematest.ReadExample("plan.json")
	p, err := contract.ParsePlan(b, "01m4zwek75be66z5a1xnm9v2e1")
	if err != nil {
		t.Fatal(err)
	}
	if pr, ok := p.Primary(); !ok || pr.Lock == nil || pr.Lock.Mode != "governance" {
		t.Fatalf("primary: %+v", pr)
	}
	if len(p.Secondaries()) != 1 {
		t.Fatal("secondaries")
	}
	if _, err := contract.ParsePlan(b, "01m4zwek75be66z5a1xnm9v2e2"); err != contract.ErrWrongEnvironment {
		t.Fatalf("other environment: %v", err)
	}
	newer := strings.Replace(string(b), `"version": 1`, `"version": 2`, 1)
	if _, err := contract.ParsePlan([]byte(newer), "01m4zwek75be66z5a1xnm9v2e1"); err == nil || !strings.Contains(err.Error(), "version 2") {
		t.Fatalf("a newer version must be refused by name: %v", err)
	}
}

// Retention safety rule 2: last is never below 3, whatever was written.
func TestRetentionFloor(t *testing.T) {
	p := &contract.Plan{Retention: contract.Retention{Last: 1, Daily: 30}}
	if got := p.RetentionFor(contract.Destination{}); got.Last != 3 || got.Daily != 30 {
		t.Fatalf("%+v", got)
	}
	own := &contract.Retention{Monthly: 12}
	if got := p.RetentionFor(contract.Destination{Retention: own}); got.Last != 3 || got.Monthly != 12 || got.Daily != 0 {
		t.Fatalf("destination policy: %+v", got)
	}
}

// A "." or ".." segment in a restore's paths or prefix is refused with
// contract.ErrUnsafePath, which the runner turns into run.refused invalid_request.
func TestRestorePathsAreChecked(t *testing.T) {
	raw, _ := schematest.ReadExample("request-restore.json")
	var m map[string]any
	json.Unmarshal(raw, &m)
	env := m["environment"].(string)
	if _, err := contract.ParseRequest(raw, env, contract.RequestRestore); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		paths  []string
		prefix string
	}{{[]string{"a/../b"}, ""}, {[]string{"./a"}, ""}, {nil, "restore-x/../"}, {nil, ".."}} {
		rs := m["restore"].(map[string]any)
		rs["paths"] = c.paths
		if c.paths == nil {
			rs["paths"] = []string{}
		}
		rs["target"].(map[string]any)["prefix"] = c.prefix
		b, _ := json.Marshal(m)
		if _, err := contract.ParseRequest(b, env, contract.RequestRestore); !errors.Is(err, contract.ErrUnsafePath) {
			t.Errorf("paths %v prefix %q: %v", c.paths, c.prefix, err)
		}
	}
}
