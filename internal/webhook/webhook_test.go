package webhook

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestSignAndVerify(t *testing.T) {
	body := []byte(`{"version":1}`)
	now := time.Unix(1764600000, 0)
	sig := Sign("s", now.Unix(), body)
	if err := Verify("s", "1764600000", sig, body, now); err != nil {
		t.Fatal(err)
	}
	if Verify("s", "1764600000", sig, body, now.Add(6*time.Minute)) == nil {
		t.Fatal("old timestamp accepted")
	}
	if Verify("other", "1764600000", sig, body, now) == nil {
		t.Fatal("wrong secret accepted")
	}
	if len(sig) != len("sha256=")+64 {
		t.Fatal(sig)
	}
}

func TestRetriesThenSucceeds(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if err := Verify("sec", r.Header.Get("X-Brewless-Timestamp"), r.Header.Get("X-Brewless-Signature"), b, time.Now()); err != nil {
			t.Errorf("bad signature: %v", err)
		}
		if n.Add(1) < 3 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	s := New(srv.URL, "sec")
	var slept []time.Duration
	s.Sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	if err := s.Send(context.Background(), []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 3 || len(slept) != 2 || slept[0] != 10*time.Second || slept[1] != 30*time.Second {
		t.Fatalf("attempts %d, waits %v", n.Load(), slept)
	}
}

func TestGivesUpAfterFiveRetries(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.Add(1); w.WriteHeader(502) }))
	defer srv.Close()
	s := New(srv.URL, "sec")
	s.Sleep = func(context.Context, time.Duration) error { return nil }
	if err := s.Send(context.Background(), []byte(`{}`)); err == nil {
		t.Fatal("expected failure")
	}
	if n.Load() != 6 {
		t.Fatalf("attempts %d, want 1 + 5 retries", n.Load())
	}
}

func TestPermanentStops(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.Add(1); w.WriteHeader(401) }))
	defer srv.Close()
	s := New(srv.URL, "sec")
	s.Sleep = func(context.Context, time.Duration) error { return nil }
	if err := s.Send(context.Background(), []byte(`{}`)); err == nil || n.Load() != 1 {
		t.Fatalf("err %v attempts %d", err, n.Load())
	}
	big := make([]byte, MaxBody+1)
	if err := s.Once(context.Background(), big); err == nil {
		t.Fatal("over 1 MiB sent")
	}
}
