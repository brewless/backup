package contract

import (
	"errors"
	"fmt"
	"strings"

	"github.com/brewless/backup/internal/ids"
)

// Restore tests (BL-402, contract "Restore tests"): the control plane makes
// a temporary database, writes a restore-test request and starts
// `run restore-test --request <id>` in the …-restore job. The runner loads
// every database of the recovery point into its temporary target and checks
// it, and reads a sample of every bucket's objects back from the repository
// and compares them with the manifest. It removes nothing: the control plane
// removes the temporary databases when the report arrives, and a reaper
// removes what was left behind.

const (
	// RequestRestoreTest is the request kind.
	RequestRestoreTest = "restore-test"
	// EventRestoreTested is the report event.
	EventRestoreTested = "restore.tested"

	// Check statuses.
	CheckPassed  = "passed"
	CheckFailed  = "failed"
	CheckSkipped = "skipped"

	// Check names.
	CheckRestore    = "restore"
	CheckTables     = "tables"
	CheckRows       = "rows"
	CheckExtensions = "extensions"
	CheckSample     = "sample"

	// RestoreTestPrefix starts the name of every temporary database.
	RestoreTestPrefix = "brewless-restore-test-"

	// RestoreTestMaxSample is the most objects a bucket test reads back.
	RestoreTestMaxSample = 100
)

// RestoreTestRequest is the body of a restore-test request.
type RestoreTestRequest struct {
	Point       string                `json:"point"`
	Destination string                `json:"destination"`
	Databases   []RestoreTestDatabase `json:"databases"`
	Buckets     []RestoreTestBucket   `json:"buckets"`
}

// RestoreTestDatabase is one database item to load into its temporary target.
type RestoreTestDatabase struct {
	Item   string `json:"item"`
	Target Target `json:"target"`
	// ExpectTables are tables that must exist after the load, named by the
	// framework adapter of the control plane (Laravel: migrations).
	ExpectTables []string `json:"expect_tables"`
	// RowTolerancePercent is how far a table's exact row count may be from
	// the estimate in the dump's meta; RowMinimum is the smallest estimate
	// that is compared at all (an estimate of a small table means little).
	RowTolerancePercent int   `json:"row_tolerance_percent"`
	RowMinimum          int64 `json:"row_minimum"`
}

// RestoreTestBucket is one bucket item to sample.
type RestoreTestBucket struct {
	Item   string `json:"item"`
	Sample int    `json:"sample"`
	// MaxObjectBytes leaves larger objects out of the sample, so a test
	// stays within the job's time and costs; 0 means no limit.
	MaxObjectBytes int64 `json:"max_object_bytes,omitempty"`
}

// RestoreTested is the data of restore.tested.
type RestoreTested struct {
	Request     string              `json:"request"`
	Status      string              `json:"status"`
	Point       string              `json:"point"`
	Destination string              `json:"destination"`
	Items       []RestoreTestResult `json:"items"`
	Error       *Error              `json:"error"`
}

// RestoreTestResult is one item of restore.tested. Status is passed,
// failed or skipped. Never an object key or a row: counts, sizes and
// table names.
type RestoreTestResult struct {
	ID      string        `json:"id"`
	Kind    string        `json:"kind"`
	Name    string        `json:"name"`
	Status  string        `json:"status"`
	Checks  []CheckResult `json:"checks"`
	Bytes   int64         `json:"bytes"`
	Objects int64         `json:"objects"`
	Seconds int64         `json:"seconds"`
	Error   *Error        `json:"error"`
}

// CheckResult is one check of an item. Expected and Actual are counts;
// Tables names at most ten tables that failed the check.
type CheckResult struct {
	Name     string   `json:"name"`
	Status   string   `json:"status"`
	Expected *int64   `json:"expected"`
	Actual   *int64   `json:"actual"`
	Tables   []string `json:"tables,omitempty"`
	Reason   string   `json:"reason,omitempty"`
}

func checkRestoreTest(t *RestoreTestRequest) error {
	if t == nil {
		return errors.New("no restore_test body")
	}
	if !strings.HasPrefix(t.Point, "run:") || len(t.Point) <= len("run:") {
		return fmt.Errorf("point %q is not run:<run_id>", t.Point)
	}
	if !ids.IsULID(t.Destination) {
		return fmt.Errorf("destination %q is not a ULID", t.Destination)
	}
	if len(t.Databases) == 0 && len(t.Buckets) == 0 {
		return errors.New("a restore test without databases or buckets")
	}
	for _, d := range t.Databases {
		if !ids.IsULID(d.Item) {
			return fmt.Errorf("item %q is not a ULID", d.Item)
		}
		// Only a temporary Serverless SQL Database, signed in to as the
		// restore identity: never the environment's own database or secret.
		if d.Target.Kind != TargetServerlessDatabase || d.Target.Credentials != "iam" {
			return errors.New("a restore test target is a serverless_database with credentials iam")
		}
		if err := checkTarget(d.Target); err != nil {
			return err
		}
		if !strings.HasPrefix(d.Target.Name, RestoreTestPrefix) {
			return fmt.Errorf("a restore test target is named %s…", RestoreTestPrefix)
		}
		if d.Target.ExternalID == "" || d.Target.Database == "" {
			return errors.New("a restore test target needs external_id and database")
		}
		if d.RowTolerancePercent < 0 || d.RowTolerancePercent > 100 || d.RowMinimum < 0 {
			return errors.New("row_tolerance_percent is 0 to 100 and row_minimum at least 0")
		}
	}
	for _, b := range t.Buckets {
		if !ids.IsULID(b.Item) {
			return fmt.Errorf("item %q is not a ULID", b.Item)
		}
		if b.Sample < 1 || b.Sample > RestoreTestMaxSample {
			return fmt.Errorf("sample is 1 to %d", RestoreTestMaxSample)
		}
	}
	return nil
}
