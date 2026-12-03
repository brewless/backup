package runner

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/scw"
)

// refusingSecretManager answers like Scaleway under the runner's condition
// on resource.name: a list by name is refused 403, a secret by id is not.
type refusingSecretManager struct {
	mu       sync.Mutex
	lists    int
	versions map[string][]string
}

func (f *refusingSecretManager) server(t *testing.T) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /secret-manager/v1beta1/regions/{region}/secrets", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.lists++
		f.mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"type":"permissions_denied"}`))
	})
	mux.HandleFunc("GET /secret-manager/v1beta1/regions/{region}/secrets/{id}/versions/{rev}/access", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		vs := f.versions[r.PathValue("id")]
		if len(vs) == 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"data": base64.StdEncoding.EncodeToString([]byte(vs[len(vs)-1]))})
	})
	mux.HandleFunc("POST /secret-manager/v1beta1/regions/{region}/secrets/{id}/versions", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Data string `json:"data"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &in)
		data, _ := base64.StdEncoding.DecodeString(in.Data)
		f.mu.Lock()
		f.versions[r.PathValue("id")] = append(f.versions[r.PathValue("id")], string(data))
		n := len(f.versions[r.PathValue("id")])
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"revision": n})
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func runnerKeyRunner(base, secretID string) *Runner {
	return &Runner{
		Env:  &Env{Region: "fr-par", ProjectID: "p", RunnerKeySecretID: secretID},
		Plan: &contract.Plan{Application: "app", EnvironmentSlug: "production"},
		API:  scw.New(base, "key"),
	}
}

func TestRunnerKeyIsMadeByIDWithoutListingSecrets(t *testing.T) {
	f := &refusingSecretManager{versions: map[string][]string{"sec-1": {""}}}
	s := f.server(t)
	r := runnerKeyRunner(s.URL, "sec-1")

	if err := r.ensureRunnerKey(context.Background()); err != nil {
		t.Fatalf("ensureRunnerKey: %v", err)
	}
	if f.lists != 0 {
		t.Fatalf("listed secrets %d times; the condition refuses that", f.lists)
	}
	if got := f.versions["sec-1"]; len(got) != 2 || got[1] != r.Env.RepositoryPassword || len(r.Env.RepositoryPassword) < 32 {
		t.Fatalf("the new key is not stored as the next version: %d versions", len(got))
	}
}

func TestRunnerKeyIsReadByID(t *testing.T) {
	key := "0123456789abcdef0123456789abcdef0123456789"
	f := &refusingSecretManager{versions: map[string][]string{"sec-1": {"", key}}}
	s := f.server(t)
	r := runnerKeyRunner(s.URL, "sec-1")

	if err := r.ensureRunnerKey(context.Background()); err != nil {
		t.Fatalf("ensureRunnerKey: %v", err)
	}
	if r.Env.RepositoryPassword != key || len(f.versions["sec-1"]) != 2 || f.lists != 0 {
		t.Fatal("an existing key is read by id and not replaced")
	}
}

// Without BB_RUNNER_KEY_SECRET_ID the runner does not search for the
// secret (contract "Variables": it never lists or searches secrets); the
// backup fails with secret_missing.
func TestRunnerKeyWithoutIDDoesNotList(t *testing.T) {
	f := &refusingSecretManager{versions: map[string][]string{}}
	s := f.server(t)
	r := runnerKeyRunner(s.URL, "")

	err := r.ensureRunnerKey(context.Background())
	if err == nil || !strings.Contains(err.Error(), "BB_RUNNER_KEY_SECRET_ID") || f.lists != 0 {
		t.Fatalf("without BB_RUNNER_KEY_SECRET_ID: %v, %d lists", err, f.lists)
	}
}
