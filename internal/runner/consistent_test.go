package runner

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/webhook"
)

// maintenanceHook answers the maintenance events as the control plane does.
type maintenanceHook struct {
	*httptest.Server
	mu     sync.Mutex
	events []string
	answer string
}

func newMaintenanceHook(t *testing.T, answer string) *maintenanceHook {
	h := &maintenanceHook{answer: answer}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if err := webhook.Verify("s3cret", r.Header.Get("X-Brewless-Timestamp"), r.Header.Get("X-Brewless-Signature"), b, time.Now()); err != nil {
			w.WriteHeader(401)
			return
		}
		var rep contract.Report
		_ = json.Unmarshal(b, &rep)
		h.mu.Lock()
		h.events = append(h.events, rep.Event)
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if rep.Event == contract.EventMaintenanceUp {
			_, _ = w.Write([]byte(`{"maintenance":"up"}`))
			return
		}
		_, _ = w.Write([]byte(h.answer))
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *maintenanceHook) seen() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.events...)
}

func consistentRunner(url string, c *contract.Consistent) *Runner {
	r := New(&Env{Environment: envID, WebhookURL: url, WebhookSecret: "s3cret"}, "backup", "schedule")
	r.Plan = &contract.Plan{Consistent: c}
	return r
}

func TestConsistentDownForTheDatabasesOnly(t *testing.T) {
	h := newMaintenanceHook(t, `{"maintenance":"down"}`)
	r := consistentRunner(h.URL, &contract.Consistent{Scope: "databases", MaxSeconds: 600})
	ctx := context.Background()
	fin := &contract.RunFinished{}

	db := r.consistentStep(ctx, contract.Item{ID: "01m50050fz9g3ap6az4zajqk2m", Kind: contract.KindServerlessDatabase, Method: "native_export"}, fin)
	if db.Method != "dump" {
		t.Fatalf("a database while down is dumped directly, got %q", db.Method)
	}
	res := contract.ItemResult{Status: contract.StatusSuccessful}
	r.consistentResult(&res)
	if res.Consistent == nil || !*res.Consistent {
		t.Fatal("a database taken while down is marked consistent")
	}
	r.consistentStep(ctx, contract.Item{ID: "01m5abc0000000000000000000", Kind: contract.KindBucket}, fin)
	bucket := contract.ItemResult{Status: contract.StatusSuccessful}
	r.consistentResult(&bucket)
	if bucket.Consistent != nil {
		t.Fatal("a bucket after the databases is not taken while down")
	}
	r.consistentStep(ctx, contract.Item{}, fin)

	if got := h.seen(); len(got) != 2 || got[0] != contract.EventMaintenanceDown || got[1] != contract.EventMaintenanceUp {
		t.Fatalf("down once, up once: %v", got)
	}
	if fin.Maintenance == nil || fin.Maintenance.Status != "down" || fin.Maintenance.DownAt == nil || fin.Maintenance.UpAt == nil {
		t.Fatalf("maintenance outcome: %+v", fin.Maintenance)
	}
}

func TestConsistentRefusedIsAnOrdinaryBackup(t *testing.T) {
	h := newMaintenanceHook(t, `{"maintenance":"refused","reason":"maintenance_not_shared"}`)
	r := consistentRunner(h.URL, &contract.Consistent{Scope: "run", MaxSeconds: 600})
	fin := &contract.RunFinished{}

	db := r.consistentStep(context.Background(), contract.Item{ID: "01m50050fz9g3ap6az4zajqk2m", Kind: contract.KindServerlessDatabase, Method: "native_export"}, fin)
	r.consistentStep(context.Background(), contract.Item{}, fin)

	if db.Method != "native_export" {
		t.Fatal("refused: the plan's method stays")
	}
	if fin.Maintenance == nil || fin.Maintenance.Status != "refused" || fin.Maintenance.Reason != "maintenance_not_shared" {
		t.Fatalf("%+v", fin.Maintenance)
	}
	if got := h.seen(); len(got) != 1 {
		t.Fatalf("nothing to lift after a refusal: %v", got)
	}
}

func TestConsistentComesBackAtMaxSeconds(t *testing.T) {
	h := newMaintenanceHook(t, `{"maintenance":"down"}`)
	r := consistentRunner(h.URL, &contract.Consistent{Scope: "run", MaxSeconds: 1})
	fin := &contract.RunFinished{}
	r.consistentStep(context.Background(), contract.Item{ID: "01m50050fz9g3ap6az4zajqk2m", Kind: contract.KindServerlessDatabase}, fin)

	deadline := time.Now().Add(5 * time.Second)
	for len(h.seen()) < 2 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if got := h.seen(); len(got) != 2 || got[1] != contract.EventMaintenanceUp {
		t.Fatalf("up at max_seconds: %v", got)
	}
	r.consistentStep(context.Background(), contract.Item{}, fin)
	if fin.Maintenance.Reason != "max_seconds" || len(h.seen()) != 2 {
		t.Fatalf("lifted once, at max_seconds: %+v %v", fin.Maintenance, h.seen())
	}
}

func TestWithoutConsistentNothingIsAsked(t *testing.T) {
	h := newMaintenanceHook(t, `{"maintenance":"down"}`)
	r := consistentRunner(h.URL, nil)
	fin := &contract.RunFinished{}
	r.consistentStep(context.Background(), contract.Item{ID: "x", Kind: contract.KindServerlessDatabase, Method: "native_export"}, fin)
	r.consistentStep(context.Background(), contract.Item{}, fin)
	if len(h.seen()) != 0 || fin.Maintenance != nil {
		t.Fatal("no consistent mode, no maintenance")
	}
}
