package runner

import (
	"strings"
	"testing"

	"github.com/brewless/backup/internal/contract"
)

// A copy that would not fit is refused before anything is copied: above
// limits.copy_bytes, or above the free disk space less the headroom.
func TestCopyFitsOnDisk(t *testing.T) {
	dir := t.TempDir()
	r := &Runner{Plan: &contract.Plan{Limits: contract.Limits{CopyBytes: 8_000_000_000}}}
	if err := r.fitsOnDisk(dir, 1<<20); err != nil {
		t.Fatalf("1 MiB: %v", err)
	}
	if err := r.fitsOnDisk(dir, 8_000_000_001); err == nil || !strings.Contains(err.Error(), "limits.copy_bytes") {
		t.Fatalf("above copy_bytes: %v", err)
	}
	r.Plan.Limits.CopyBytes = 0
	if err := r.fitsOnDisk(dir, 1<<62); err == nil || !strings.Contains(err.Error(), "disk has") {
		t.Fatalf("above the free space: %v", err)
	}
}

// Without source the bucket is copied; mount only when the plan says so.
func TestBucketSourceDefault(t *testing.T) {
	r := &Runner{Env: &Env{}}
	if _, ok := NewBucketSource(r, contract.Item{Region: "fr-par"}).(copySource); !ok {
		t.Fatal("no source: not copy")
	}
	if _, ok := NewBucketSource(r, contract.Item{Region: "fr-par", Source: contract.SourceMount}).(mountSource); !ok {
		t.Fatal("source mount: not mount")
	}
}
