package runner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/brewless/backup/internal/scw"
)

// The control plane names the principal (BB_PRINCIPAL): the runner signs in to
// Serverless SQL with it and never asks IAM, which the runner's policy refuses
// (403 on the dr-drill on test, 17 December 2026).
func TestPrincipalFromTheControlPlaneSkipsIAM(t *testing.T) {
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/iam/") {
			asked++
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"type":"permissions_denied","message":"insufficient permissions"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	r := &Runner{Env: &Env{AccessKey: "SCWKEY", Principal: "app-1"}, API: scw.New(srv.URL, "secret")}
	got, err := r.principal(context.Background())
	if err != nil || got != "app-1" || asked != 0 {
		t.Fatalf("principal = %q, %v, IAM asked %d times; want app-1 without IAM", got, err, asked)
	}

	r.Env.Principal = ""
	if _, err := r.principal(context.Background()); err == nil || asked != 1 {
		t.Fatalf("without BB_PRINCIPAL the runner asks IAM: err %v, asked %d", err, asked)
	}
}
