// Package state reads and writes the environment's prefix in the state
// bucket (contract "The state bucket").
package state

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/s3"
)

// Store is one environment's prefix in the state bucket.
type Store struct {
	S3     *s3.Client
	Bucket string
	Prefix string // "<environment ULID>/"
}

// New returns a store; prefix gets a trailing slash.
func New(c *s3.Client, bucket, prefix string) *Store {
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return &Store{S3: c, Bucket: bucket, Prefix: prefix}
}

func (s *Store) key(k string) string { return s.Prefix + k }

// Get reads a key under the prefix.
func (s *Store) Get(ctx context.Context, k string) ([]byte, string, error) {
	return s.S3.GetBytes(ctx, s.Bucket, s.key(k))
}

// PutJSON writes v as JSON under the prefix.
func (s *Store) PutJSON(ctx context.Context, k string, v any, o *s3.PutOptions) (string, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", err
	}
	if o == nil {
		o = &s3.PutOptions{}
	}
	o.ContentType = "application/json"
	return s.S3.Put(ctx, s.Bucket, s.key(k), b, o)
}

// Delete removes a key under the prefix.
func (s *Store) Delete(ctx context.Context, k string) error {
	return s.S3.Delete(ctx, s.Bucket, s.key(k))
}

// PlanRaw reads plan.json.
func (s *Store) PlanRaw(ctx context.Context) ([]byte, error) {
	b, _, err := s.Get(ctx, "plan.json")
	return b, err
}

// EnvSnapshotRaw reads env-snapshot.json.
func (s *Store) EnvSnapshotRaw(ctx context.Context) ([]byte, error) {
	b, _, err := s.Get(ctx, "env-snapshot.json")
	return b, err
}

// Status reads status.json with its ETag. A missing file is a nil status.
func (s *Store) Status(ctx context.Context) (*contract.Status, string, error) {
	b, etag, err := s.Get(ctx, "status.json")
	if s3.IsNotFound(err) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if err := contract.CheckVersion("status.json", b); err != nil {
		return nil, "", err
	}
	var st contract.Status
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, "", fmt.Errorf("status.json: %w", err)
	}
	return &st, etag, nil
}

// PutStatus writes status.json. With ifMatch set ("" for none) the write
// is conditional, so two runs that start at the same moment cannot both
// take the guard on stores that support conditional writes.
func (s *Store) PutStatus(ctx context.Context, st *contract.Status, ifMatch, ifNoneMatch string) (string, error) {
	return s.PutJSON(ctx, "status.json", st, &s3.PutOptions{IfMatch: ifMatch, IfNoneMatch: ifNoneMatch})
}

// RunFile is runs/<run_id>.json: the run.finished report, plus the other
// events of the run that still need delivering (never key.handover, whose
// ciphertext lives only in handover/).
type RunFile struct {
	contract.Report
	Events []contract.Report `json:"events,omitempty"`
}

// PutRun writes runs/<run_id>.json.
func (s *Store) PutRun(ctx context.Context, rf *RunFile) error {
	_, err := s.PutJSON(ctx, "runs/"+rf.RunID+".json", rf, nil)
	return err
}

// Run reads runs/<run_id>.json as raw report envelopes in delivery order.
func (s *Store) Run(ctx context.Context, runID string) ([]json.RawMessage, error) {
	b, _, err := s.Get(ctx, "runs/"+runID+".json")
	if err != nil {
		return nil, err
	}
	var rf struct {
		Events []json.RawMessage `json:"events"`
	}
	if err := json.Unmarshal(b, &rf); err != nil {
		return nil, err
	}
	// The envelope itself without "events" is the run.finished report.
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	delete(m, "events")
	finished, _ := json.Marshal(m)
	return append(rf.Events, finished), nil
}

// RequestRaw reads requests/<id>.json.
func (s *Store) RequestRaw(ctx context.Context, id string) ([]byte, error) {
	b, _, err := s.Get(ctx, "requests/"+id+".json")
	return b, err
}

// DeleteRequest removes requests/<id>.json.
func (s *Store) DeleteRequest(ctx context.Context, id string) error {
	return s.Delete(ctx, "requests/"+id+".json")
}

// PutHandover writes handover/<request>.json.
func (s *Store) PutHandover(ctx context.Context, request string, v any) error {
	_, err := s.PutJSON(ctx, "handover/"+request+".json", v, nil)
	return err
}

// PutKit writes kit/recovery.json and kit/RECOVERY.md, the same files as at
// every destination; the console's kit download reads them.
func (s *Store) PutKit(ctx context.Context, raw, md []byte) error {
	if _, err := s.S3.Put(ctx, s.Bucket, s.key("kit/recovery.json"), raw, &s3.PutOptions{ContentType: "application/json"}); err != nil {
		return err
	}
	_, err := s.S3.Put(ctx, s.Bucket, s.key("kit/RECOVERY.md"), md, &s3.PutOptions{ContentType: "text/markdown; charset=utf-8"})
	return err
}
