// Package contract holds the Go side of the documents in contract/ (the
// copy of docs/backups in brewless/app). Field names follow the JSON
// Schemas; tests in this package validate what the runner writes against
// them.
package contract

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/brewless/backup/internal/ids"
)

// Version is the major version of every document this runner reads and writes.
const Version = 1

// ErrVersionTooNew is returned for a document with a higher major version.
var ErrVersionTooNew = errors.New("document version too new")

// CheckVersion refuses a document whose "version" is higher than this
// runner knows, naming the version.
func CheckVersion(name string, raw []byte) error {
	var v struct {
		Version *int `json:"version"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if v.Version == nil {
		return fmt.Errorf("%s: no version", name)
	}
	if *v.Version > Version {
		return fmt.Errorf("%s has version %d, this runner reads %d: %w", name, *v.Version, Version, ErrVersionTooNew)
	}
	if *v.Version < 1 {
		return fmt.Errorf("%s: bad version %d", name, *v.Version)
	}
	return nil
}

// Time is a time written in RFC 3339, UTC, whole seconds.
func Time(t time.Time) time.Time { return t.UTC().Truncate(time.Second) }

// ---- plan.json ----

type Plan struct {
	Version         int           `json:"version"`
	Organisation    string        `json:"organisation"`
	Environment     string        `json:"environment"`
	Application     string        `json:"application"`
	EnvironmentSlug string        `json:"environment_slug"`
	Region          string        `json:"region"`
	WrittenAt       time.Time     `json:"written_at"`
	Enabled         bool          `json:"enabled"`
	Timezone        string        `json:"timezone"`
	Schedule        Schedule      `json:"schedule"`
	Retention       Retention     `json:"retention"`
	Secrets         bool          `json:"secrets"`
	Items           []Item        `json:"items"`
	Excluded        []Skipped     `json:"excluded"`
	Unsupported     []Skipped     `json:"unsupported"`
	Destinations    []Destination `json:"destinations"`
	Limits          Limits        `json:"limits"`
	// BuildContext is v2 (BL-401): where the source archive of the live
	// release waits. Nil: no build context is taken.
	BuildContext *BuildContext `json:"build_context,omitempty"`
	// RunnerKeyMirror is v2 (BL-401): a second copy of the runner key in
	// Secret Manager of another region (the primary repository's), so a
	// rebuild can open the repository when the environment's region is gone.
	RunnerKeyMirror *KeyMirror `json:"runner_key_mirror,omitempty"`
	// Consistent is application-consistent mode (BL-403); nil without it.
	Consistent *Consistent `json:"consistent,omitempty"`
	// ChangeFeed names the buckets read through the Object Storage log (BL-403); nil without it.
	ChangeFeed *ChangeFeed `json:"change_feed,omitempty"`
}

// KeyMirror names the runner key's second copy: its region and the id of
// its secret there (same name and path as the runner key). The runner
// reaches it only by that id.
type KeyMirror struct {
	Region string `json:"region"`
	Secret string `json:"secret"`
}

// ForeignRepository is a repository of another environment that a request
// reads (BL-401: the rebuild of an environment in another region reads the
// old environment's repository): the destination as that environment's
// plan names it, and where its runner key can be read.
type ForeignRepository struct {
	Destination Destination `json:"destination"`
	Key         SecretRef   `json:"key"`
}

// SecretRef is a secret in Secret Manager, by region and id.
type SecretRef struct {
	Region string `json:"region"`
	Secret string `json:"secret"`
}

// BuildContext names the source archive of the live release in the source
// bucket of the environment's project (contract, "Build context and
// disaster recovery").
type BuildContext struct {
	Release string `json:"release"`
	GitSHA  string `json:"git_sha"`
	Region  string `json:"region"`
	Bucket  string `json:"bucket"`
	Key     string `json:"key"`
}

type Schedule struct {
	Kind       string `json:"kind"`
	At         string `json:"at,omitempty"`
	Minute     *int   `json:"minute,omitempty"`
	Expression string `json:"expression,omitempty"`
}

type Retention struct {
	Last    int `json:"last,omitempty"`
	Hourly  int `json:"hourly,omitempty"`
	Daily   int `json:"daily,omitempty"`
	Weekly  int `json:"weekly,omitempty"`
	Monthly int `json:"monthly,omitempty"`
	Yearly  int `json:"yearly,omitempty"`
}

// Item kinds.
const (
	KindServerlessDatabase = "serverless_database"
	KindDatabase           = "database"
	KindBucket             = "bucket"
	KindConfig             = "config"
	// KindBuild is the build context (BL-401): the source of the release.
	KindBuild = "build"

	// Restore target kinds (request.schema.json).
	TargetBucket               = "bucket"
	TargetServerlessDatabase   = "serverless_database"
	TargetManagedDatabase      = "managed_database"
	TargetEnvironmentVariables = "environment_variables"
	TargetConfiguration        = "configuration"
)

type Item struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"`
	Name        string   `json:"name"`
	Region      string   `json:"region"`
	ExternalID  string   `json:"external_id,omitempty"`
	Engine      string   `json:"engine,omitempty"`
	Method      string   `json:"method,omitempty"`
	Database    string   `json:"database,omitempty"`
	Credentials string   `json:"credentials,omitempty"`
	Exclude     []string `json:"exclude,omitempty"`
	Shard       string   `json:"shard,omitempty"`
	// Source is how a bucket is read: SourceCopy (the default) or SourceMount.
	Source string `json:"source,omitempty"`
	// Databases "all" (kind database only, BL-398): every logical database
	// on the instance, each exported on its own, but the system databases
	// and ExcludeDatabases. The runner marks one database of such an item
	// with OneOf, which is never in a plan.
	Databases        string   `json:"databases,omitempty"`
	ExcludeDatabases []string `json:"exclude_databases,omitempty"`
	OneOf            string   `json:"-"`
}

// DatabasesAll is the value of Databases for every database of an instance.
const DatabasesAll = "all"

// SystemDatabases are never backed up of an instance with databases "all".
var SystemDatabases = []string{"rdb", "_rdb", "postgres", "template0", "template1"}

// AllDatabases reports whether the item backs up every database of its instance.
func (i Item) AllDatabases() bool {
	return i.Kind == KindDatabase && i.Databases == DatabasesAll
}

// IsDatabase reports whether the item is a database of either kind.
func (i Item) IsDatabase() bool {
	return i.Kind == KindServerlessDatabase || i.Kind == KindDatabase
}

type Skipped struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

type Lock struct {
	Mode string `json:"mode"`
	Days int    `json:"days"`
}

type Destination struct {
	ID        string     `json:"id"`
	Role      string     `json:"role"`
	Kind      string     `json:"kind"`
	Region    string     `json:"region"`
	Endpoint  string     `json:"endpoint"`
	Bucket    string     `json:"bucket"`
	Prefix    string     `json:"prefix"`
	PathStyle bool       `json:"path_style"`
	Lock      *Lock      `json:"lock"`
	Retention *Retention `json:"retention"`
}

type Limits struct {
	RunSeconds         int     `json:"run_seconds"`
	CheckSubsetPercent float64 `json:"check_subset_percent"`
	FullCheckDay       int     `json:"full_check_day"`
	// CopyBytes is the largest bucket the job copies to its disk (source
	// copy); a larger one runs on the temporary Instance with source mount.
	// 0: only the free disk space limits a copy.
	CopyBytes int64 `json:"copy_bytes,omitempty"`
}

// How a bucket item is read (plan item "source").
const (
	// SourceCopy copies the bucket to the job's disk with rclone copy; a
	// Serverless Job has no CAP_SYS_ADMIN and cannot mount.
	SourceCopy = "copy"
	// SourceMount mounts the bucket read-only; only on the temporary Instance.
	SourceMount = "mount"
)

// Primary returns the primary destination.
func (p *Plan) Primary() (Destination, bool) {
	for _, d := range p.Destinations {
		if d.Role == "primary" {
			return d, true
		}
	}
	return Destination{}, false
}

// Secondaries returns the secondary destinations in plan order.
func (p *Plan) Secondaries() []Destination {
	var out []Destination
	for _, d := range p.Destinations {
		if d.Role == "secondary" {
			out = append(out, d)
		}
	}
	return out
}

// Destination returns the destination with the id.
func (p *Plan) Destination(id string) (Destination, bool) {
	for _, d := range p.Destinations {
		if d.ID == id {
			return d, true
		}
	}
	return Destination{}, false
}

// Item returns the item with the id.
func (p *Plan) Item(id string) (Item, bool) {
	for _, i := range p.Items {
		if i.ID == id {
			return i, true
		}
	}
	return Item{}, false
}

// RetentionFor returns the policy of a destination: its own, or the plan's.
// last is never below 3 (retention safety rule 2), whatever was written.
func (p *Plan) RetentionFor(d Destination) Retention {
	r := p.Retention
	if d.Retention != nil {
		r = *d.Retention
	}
	if r.Last < 3 {
		r.Last = 3
	}
	return r
}

// ParsePlan decodes and checks a plan for this environment.
func ParsePlan(raw []byte, environment string) (*Plan, error) {
	if err := CheckVersion("plan.json", raw); err != nil {
		return nil, err
	}
	var p Plan
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("plan.json: %w", err)
	}
	if p.Environment != environment {
		return &p, ErrWrongEnvironment
	}
	if _, ok := p.Primary(); !ok {
		return &p, errors.New("plan.json has no primary destination")
	}
	for _, it := range p.Items {
		if it.ID == "" || it.Name == "" {
			return &p, errors.New("plan.json has an item without id or name")
		}
		switch it.Kind {
		case KindServerlessDatabase, KindDatabase:
			if it.Method != "native_export" && it.Method != "dump" {
				return &p, fmt.Errorf("plan.json: database %s has no method", it.Name)
			}
			if it.Engine != "postgresql" && it.Engine != "mysql" {
				return &p, fmt.Errorf("plan.json: database %s has no engine", it.Name)
			}
		case KindBucket:
		default:
			return &p, fmt.Errorf("plan.json: item %s has unknown kind %q", it.Name, it.Kind)
		}
	}
	return &p, nil
}

// ErrWrongEnvironment is returned for a plan or request of another environment.
var ErrWrongEnvironment = errors.New("document is for another environment")

// ---- env-snapshot.json (only what the runner needs; stored verbatim) ----

type EnvSnapshot struct {
	Version      int    `json:"version"`
	Environment  string `json:"environment"`
	ManifestHash string `json:"manifest_hash"`
	Release      *struct {
		ID     string `json:"id"`
		GitSHA string `json:"git_sha"`
		Image  string `json:"image"`
	} `json:"release"`
	Secret *struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Revision int      `json:"revision"`
		Keys     []string `json:"keys"`
	} `json:"secret"`
}

// ---- status.json ----

type Status struct {
	Version       int                    `json:"version"`
	Environment   string                 `json:"environment"`
	Runner        string                 `json:"runner"`
	UpdatedAt     time.Time              `json:"updated_at"`
	Running       *Running               `json:"running"`
	Last          *Last                  `json:"last"`
	LastSuccessAt *time.Time             `json:"last_success_at"`
	NextRunAt     *time.Time             `json:"next_run_at"`
	Unreported    []string               `json:"unreported"`
	Destinations  map[string]*DestStatus `json:"destinations"`
}

type Running struct {
	RunID       string    `json:"run_id"`
	Command     string    `json:"command"`
	StartedAt   time.Time `json:"started_at"`
	HeartbeatAt time.Time `json:"heartbeat_at"`
	Item        *string   `json:"item"`
}

type Last struct {
	RunID      string    `json:"run_id"`
	Command    string    `json:"command"`
	Status     string    `json:"status"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	Reported   bool      `json:"reported"`
}

type DestStatus struct {
	RepositoryID    *string    `json:"repository_id"`
	RepositoryBytes *int64     `json:"repository_bytes"`
	SnapshotCount   int        `json:"snapshot_count"`
	LastSuccessAt   *time.Time `json:"last_success_at"`
}

// ---- reports ----

// Events.
const (
	EventRunStarted        = "run.started"
	EventRunFinished       = "run.finished"
	EventRunRefused        = "run.refused"
	EventDestinationTested = "destination.tested"
	EventRestoreFinished   = "restore.finished"
	EventKeyHandover       = "key.handover"
	EventKeyRemoved        = "key.removed"
	EventKeyRotated        = "key.rotated"
	EventPointTagged       = "point.tagged"
	// Application-consistent mode (BL-403): asked once, never resent.
	EventMaintenanceDown = "maintenance.down"
	EventMaintenanceUp   = "maintenance.up"
	// EventRepositoryRotated ends a full rotation (BL-403).
	EventRepositoryRotated = "repository.rotated"
)

// Statuses.
const (
	StatusSuccessful = "successful"
	StatusPartial    = "partial"
	StatusFailed     = "failed"
	StatusSkipped    = "skipped"
)

type Report struct {
	Version     int       `json:"version"`
	Event       string    `json:"event"`
	Environment string    `json:"environment"`
	RunID       string    `json:"run_id"`
	At          time.Time `json:"at"`
	Data        any       `json:"data"`
}

// Error codes.
const (
	ErrConfig                 = "config"
	ErrPlan                   = "plan"
	ErrSecretMissing          = "secret_missing"
	ErrSourceUnreachable      = "source_unreachable"
	ErrSourceDenied           = "source_denied"
	ErrSourceTooLarge         = "source_too_large"
	ErrExportFailed           = "export_failed"
	ErrExportTimeout          = "export_timeout"
	ErrDumpFailed             = "dump_failed"
	ErrDestinationUnreachable = "destination_unreachable"
	ErrDestinationDenied      = "destination_denied"
	ErrDestinationFull        = "destination_full"
	ErrLockFailed             = "lock_failed"
	ErrCheckFailed            = "check_failed"
	ErrCopyFailed             = "copy_failed"
	ErrDeadline               = "deadline"
	ErrAbandoned              = "abandoned"
	ErrStale                  = "stale"
	ErrInternal               = "internal"
)

// Error is {"code","message"}. Message is scrubbed by the runner before it is set.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

type RunStarted struct {
	Command  string  `json:"command"`
	Trigger  string  `json:"trigger"`
	Runner   string  `json:"runner"`
	JobRunID *string `json:"job_run_id"`
}

type RunFinished struct {
	Command      string       `json:"command"`
	Status       string       `json:"status"`
	StartedAt    time.Time    `json:"started_at"`
	FinishedAt   time.Time    `json:"finished_at"`
	Items        []ItemResult `json:"items"`
	Destinations []DestResult `json:"destinations"`
	KitHash      *string      `json:"kit_hash"`
	Error        *Error       `json:"error"`
	// Maintenance says how application-consistent mode went; nil without it (BL-403).
	Maintenance *Maintenance `json:"maintenance,omitempty"`
}

type ItemResult struct {
	ID          string            `json:"id"`
	Kind        string            `json:"kind"`
	Name        string            `json:"name"`
	Status      string            `json:"status"`
	SnapshotIDs map[string]string `json:"snapshot_ids"`
	BytesRead   int64             `json:"bytes_read"`
	BytesAdded  int64             `json:"bytes_added"`
	Files       int64             `json:"files"`
	Fallback    *string           `json:"fallback"`
	StartedAt   time.Time         `json:"started_at"`
	FinishedAt  time.Time         `json:"finished_at"`
	Error       *Error            `json:"error"`
	// Consistent is true for a database taken while the application was in maintenance mode (BL-403).
	Consistent *bool `json:"consistent,omitempty"`
	// ChangeFeed says how a bucket of the plan's change_feed was taken (BL-403).
	ChangeFeed *FeedResult `json:"change_feed,omitempty"`
	// Databases is set for an item with databases "all": one entry per
	// logical database (BL-398).
	Databases []DatabaseResult `json:"databases,omitempty"`
}

// DatabaseResult is one logical database of an item with databases "all".
type DatabaseResult struct {
	Name        string            `json:"name"`
	Status      string            `json:"status"`
	SnapshotIDs map[string]string `json:"snapshot_ids"`
	BytesRead   int64             `json:"bytes_read"`
	BytesAdded  int64             `json:"bytes_added"`
	Fallback    *string           `json:"fallback"`
	Error       *Error            `json:"error"`
}

type DestResult struct {
	ID              string  `json:"id"`
	Status          string  `json:"status"`
	RepositoryID    *string `json:"repository_id"`
	RepositoryBytes *int64  `json:"repository_bytes"`
	BytesAdded      int64   `json:"bytes_added"`
	Copied          bool    `json:"copied"`
	Checked         bool    `json:"checked"`
	Forgotten       int     `json:"forgotten"`
	Error           *Error  `json:"error"`
}

type RunRefused struct {
	Command      string  `json:"command"`
	Reason       string  `json:"reason"`
	RunningRunID *string `json:"running_run_id"`
	// Request is set when the refused run was started for a request.
	Request *string `json:"request,omitempty"`
}

type Capabilities struct {
	Put        bool    `json:"put"`
	Get        bool    `json:"get"`
	List       bool    `json:"list"`
	Delete     bool    `json:"delete"`
	Versioning bool    `json:"versioning"`
	ObjectLock bool    `json:"object_lock"`
	LockMode   *string `json:"lock_mode"`
	Multipart  bool    `json:"multipart"`
}

type DestinationTested struct {
	Destination  string       `json:"destination"`
	OK           bool         `json:"ok"`
	Capabilities Capabilities `json:"capabilities"`
	Error        *Error       `json:"error"`
}

type Download struct {
	Bucket    string    `json:"bucket"`
	Key       string    `json:"key"`
	ExpiresAt time.Time `json:"expires_at"`
}

type RestoreFinished struct {
	Request   string         `json:"request"`
	Status    string         `json:"status"`
	Target    any            `json:"target"`
	Bytes     int64          `json:"bytes"`
	Objects   int64          `json:"objects"`
	Download  *Download      `json:"download"`
	Variables *VariablesDiff `json:"variables,omitempty"`
	Error     *Error         `json:"error"`
}

// VariablesDiff is the outcome of a variables restore: key names only,
// never values.
type VariablesDiff struct {
	Added   []string `json:"added"`
	Removed []string `json:"removed"`
	Changed []string `json:"changed"`
	Applied bool     `json:"applied"`
	// After an apply: the new revision, every name in it and the sha256
	// hex of the dotenv written. Revision is also set after a compare, as
	// the revision the compare ran against.
	Revision int      `json:"revision,omitempty"`
	Keys     []string `json:"keys,omitempty"`
	Checksum string   `json:"checksum,omitempty"`
}

type KeyHandover struct {
	Request    string            `json:"request"`
	Ciphertext string            `json:"ciphertext"`
	Algorithm  string            `json:"algorithm"`
	KeyIDs     map[string]string `json:"key_ids"`
}

// PointTagged is the data of point.tagged: a pin or unpin per destination.
type PointTagged struct {
	Request      string         `json:"request"`
	Point        string         `json:"point"`
	Pinned       bool           `json:"pinned"`
	Destinations []PointTagDest `json:"destinations"`
}

// PointTagDest is one destination of point.tagged, the first fields of a
// run.finished destination; Status is successful or failed.
type PointTagDest struct {
	ID              string  `json:"id"`
	Status          string  `json:"status"`
	RepositoryID    *string `json:"repository_id"`
	RepositoryBytes *int64  `json:"repository_bytes"`
	Error           *Error  `json:"error"`
}

type KeyRemoved struct {
	Request string            `json:"request"`
	KeyIDs  map[string]string `json:"key_ids"`
	Error   *Error            `json:"error"`
}

// KeyRotated reports a rotate-key run. On success KeyIDs are the new key
// files, ReplacedKeyIDs the old runner key's files (for the remove-key
// request that follows) and Revision the runner key secret's new version.
// On a failure nothing is replaced: KeyIDs then lists the key files already
// added, which open nothing and wait for a remove-key request.
type KeyRotated struct {
	Request        string            `json:"request"`
	KeyIDs         map[string]string `json:"key_ids"`
	ReplacedKeyIDs map[string]string `json:"replaced_key_ids"`
	Revision       *int              `json:"revision"`
	Error          *Error            `json:"error"`
}

// ---- requests/<id>.json ----

type Request struct {
	Version         int                     `json:"version"`
	ID              string                  `json:"id"`
	Environment     string                  `json:"environment"`
	Kind            string                  `json:"kind"`
	WrittenAt       time.Time               `json:"written_at"`
	ExpiresAt       time.Time               `json:"expires_at"`
	Restore         *RestoreRequest         `json:"restore,omitempty"`
	Dump            *DumpRequest            `json:"dump,omitempty"`
	TestDestination *TestDestinationRequest `json:"test_destination,omitempty"`
	RecoveryKey     *RecoveryKeyRequest     `json:"recovery_key,omitempty"`
	RemoveKey       *RemoveKeyRequest       `json:"remove_key,omitempty"`
	RotateKey       *RotateKeyRequest       `json:"rotate_key,omitempty"`
	// Pin is the body of both pin and unpin.
	Pin *PointRequest `json:"pin,omitempty"`
	// Rotate is the body of a full rotation (BL-403).
	Rotate *RotateRequest `json:"rotate,omitempty"`
	// RestoreTest is the body of a restore-test request (restoretest.go).
	RestoreTest *RestoreTestRequest `json:"restore_test,omitempty"`
}

type Target struct {
	ID          string `json:"id,omitempty"`
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	Region      string `json:"region,omitempty"`
	ExternalID  string `json:"external_id,omitempty"`
	Credentials string `json:"credentials,omitempty"`
	Database    string `json:"database,omitempty"`
	Prefix      string `json:"prefix,omitempty"`
	// With credentials environment: the environment's secret id, and for
	// a Managed Database its host and port.
	Secret string `json:"secret,omitempty"`
	Host   string `json:"host,omitempty"`
	Port   int    `json:"port,omitempty"`
}

type RestoreRequest struct {
	Point       string   `json:"point"`
	Destination string   `json:"destination"`
	Item        string   `json:"item"`
	Paths       []string `json:"paths"`
	Target      Target   `json:"target"`
	Overwrite   bool     `json:"overwrite"`
	// Apply is only for an environment_variables target: write the
	// snapshot's values as a new revision of the environment's secret.
	Apply bool `json:"apply,omitempty"`
	// With apply: the keys to restore, and the secret revision the compare
	// ran against.
	Names    []string `json:"names,omitempty"`
	Revision int      `json:"revision,omitempty"`
	// Repository, when set, is read instead of the plan's destination (BL-401).
	Repository *ForeignRepository `json:"repository,omitempty"`
	// Database is the logical database of an item with databases "all" (BL-398).
	Database string `json:"database,omitempty"`
}

type DumpRequest struct {
	Point       string `json:"point"`
	Destination string `json:"destination"`
	Item        string `json:"item"`
	Path        string `json:"path"`
	Upload      struct {
		Bucket    string    `json:"bucket"`
		Key       string    `json:"key"`
		Region    string    `json:"region,omitempty"`
		ExpiresAt time.Time `json:"expires_at"`
	} `json:"upload"`
	// Repository, when set, is read instead of the plan's destination (BL-401).
	Repository *ForeignRepository `json:"repository,omitempty"`
	// Database is the logical database of an item with databases "all" (BL-398).
	Database string `json:"database,omitempty"`
}

type TestDestinationRequest struct {
	Destination string `json:"destination"`
}

type RecoveryKeyRequest struct {
	PublicKey string `json:"public_key"`
	// Algorithm is "HPKE-MLKEM768X25519" or "RSA-OAEP-256"; empty means
	// RSA-OAEP-256, as a control plane from before the hybrid KEM asks.
	Algorithm string   `json:"algorithm,omitempty"`
	Replaces  []string `json:"replaces"`
}

type RemoveKeyRequest struct {
	KeyIDs map[string]string `json:"key_ids"`
}

// RotateKeyRequest has no fields yet; the runner rotates the key it was
// started with, on every destination of the plan.
type RotateKeyRequest struct{}

// PointRequest names a recovery point ("run:<run_id>") to pin or unpin;
// both kinds run as `maintain --request <id>`.
type PointRequest struct {
	Point string `json:"point"`
}

// Request kinds.
const (
	RequestRestore         = "restore"
	RequestDump            = "dump"
	RequestTestDestination = "test-destination"
	RequestRecoveryKey     = "recovery-key"
	RequestRemoveKey       = "remove-key"
	RequestRotateKey       = "rotate-key"
	RequestPin             = "pin"
	RequestUnpin           = "unpin"
	// RequestRotate copies every destination into a new repository with a new master key (BL-403).
	RequestRotate = "rotate"
)

// MaintainRequests are the kinds `maintain --request <id>` runs: every
// request that deletes or replaces files in a repository, which only the
// prune identity may do (contract "Identities").
var MaintainRequests = map[string]bool{RequestPin: true, RequestUnpin: true, RequestRemoveKey: true}

// RequestKind reads a request's kind without checking the rest.
func RequestKind(raw []byte) (string, error) {
	var r struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", fmt.Errorf("request: %w", err)
	}
	return r.Kind, nil
}

// ErrUnsafePath marks a request whose paths or prefix hold a "." or ".."
// segment (contract "Requests from the control plane"); the runner refuses
// it (run.refused, reason invalid_request) and writes nothing.
var ErrUnsafePath = errors.New("unsafe path")

// CheckObjectPath refuses an object key, key prefix or path inside a
// snapshot with a "." or ".." segment.
func CheckObjectPath(what, p string) error {
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return fmt.Errorf("%w: %s %q has a %q segment", ErrUnsafePath, what, p, seg)
		}
	}
	return nil
}

// ParseRequest decodes a request and checks environment and kind.
func ParseRequest(raw []byte, environment, kind string) (*Request, error) {
	if err := CheckVersion("request", raw); err != nil {
		return nil, err
	}
	var r Request
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	if r.Environment != environment {
		return &r, ErrWrongEnvironment
	}
	if r.Kind != kind {
		return &r, fmt.Errorf("request %s is a %s request, not %s", r.ID, r.Kind, kind)
	}
	ok := false
	switch kind {
	case RequestRestore:
		ok = r.Restore != nil
		if ok {
			if err := checkTarget(r.Restore.Target); err != nil {
				return &r, fmt.Errorf("request %s: %w", r.ID, err)
			}
			if r.Restore.Apply && (r.Restore.Names == nil || r.Restore.Revision < 1) {
				return &r, fmt.Errorf("request %s: apply needs names and revision", r.ID)
			}
			for _, p := range r.Restore.Paths {
				if err := CheckObjectPath("path", p); err != nil {
					return &r, fmt.Errorf("request %s: %w", r.ID, err)
				}
			}
			if err := CheckObjectPath("prefix", r.Restore.Target.Prefix); err != nil {
				return &r, fmt.Errorf("request %s: %w", r.ID, err)
			}
		}
	case RequestDump:
		ok = r.Dump != nil
	case RequestTestDestination:
		ok = r.TestDestination != nil
	case RequestRecoveryKey:
		ok = r.RecoveryKey != nil
	case RequestRemoveKey:
		ok = r.RemoveKey != nil
	case RequestRotateKey:
		ok = r.RotateKey != nil
	case RequestRotate:
		ok = r.Rotate != nil && len(r.Rotate.Destinations) > 0
		if ok {
			for _, d := range r.Rotate.Destinations {
				if !ids.IsULID(d.ID) || !validPrefix(d.Prefix) {
					return &r, fmt.Errorf("request %s: destination %q with prefix %q", r.ID, d.ID, d.Prefix)
				}
			}
		}
	case RequestRestoreTest:
		ok = r.RestoreTest != nil
		if ok {
			if err := checkRestoreTest(r.RestoreTest); err != nil {
				return &r, fmt.Errorf("request %s: %w", r.ID, err)
			}
		}
	case RequestPin, RequestUnpin:
		p := r.Pin
		ok = p != nil
		if ok && (!strings.HasPrefix(p.Point, "run:") || len(p.Point) <= len("run:")) {
			return &r, fmt.Errorf("request %s: point %q is not run:<run_id>", r.ID, p.Point)
		}
	}
	if !ok {
		return &r, fmt.Errorf("request %s has no %s body", r.ID, kind)
	}
	return &r, nil
}

// checkTarget holds a restore target to request.schema.json: Brewless's own
// ULID and one of the Scaleway target kinds.
func checkTarget(t Target) error {
	if !ids.IsULID(t.ID) {
		return fmt.Errorf("restore target id %q is not a ULID", t.ID)
	}
	switch t.Kind {
	case TargetBucket, TargetServerlessDatabase, TargetManagedDatabase, TargetEnvironmentVariables, TargetConfiguration:
	default:
		return fmt.Errorf("restore target kind %q is not supported", t.Kind)
	}
	if t.Name == "" {
		return errors.New("restore target has no name")
	}
	if t.Credentials == "environment" && t.Secret == "" {
		return errors.New("restore target with credentials environment has no secret")
	}
	return nil
}

// ---- recovery.json ----

type Recovery struct {
	Version         int                `json:"version"`
	Layout          int                `json:"layout"`
	WrittenAt       time.Time          `json:"written_at"`
	Runner          string             `json:"runner"`
	Organisation    string             `json:"organisation"`
	Application     string             `json:"application"`
	Environment     string             `json:"environment"`
	EnvironmentSlug string             `json:"environment_slug"`
	Repositories    []RecoveryRepo     `json:"repositories"`
	Points          []RecoveryPoint    `json:"points"`
	Databases       []RecoveryDatabase `json:"databases"`
	Buckets         []RecoveryBucket   `json:"buckets"`
	Configuration   RecoveryConfig     `json:"configuration"`
	NotIncluded     []NotIncluded      `json:"not_included"`
	Tools           map[string]string  `json:"tools"`
}

type RecoveryRepo struct {
	Destination  string  `json:"destination"`
	Role         string  `json:"role"`
	Kind         string  `json:"kind"`
	Endpoint     string  `json:"endpoint"`
	Region       string  `json:"region"`
	Bucket       string  `json:"bucket"`
	Prefix       string  `json:"prefix"`
	PathStyle    bool    `json:"path_style"`
	RepositoryID string  `json:"repository_id"`
	Format       int     `json:"format"`
	Immutable    *string `json:"immutable"`
}

type RecoveryPoint struct {
	RunID     string             `json:"run_id"`
	At        time.Time          `json:"at"`
	Pinned    bool               `json:"pinned"`
	GitSHA    *string            `json:"git_sha"`
	Snapshots []RecoverySnapshot `json:"snapshots"`
}

type RecoverySnapshot struct {
	Item  string `json:"item"`
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	ID    string `json:"id"`
	Part  string `json:"part,omitempty"`
	Shard string `json:"shard,omitempty"`
}

type Extension struct {
	Name    string  `json:"name"`
	Version *string `json:"version"`
}

type RecoveryDatabase struct {
	Name          string      `json:"name"`
	Engine        string      `json:"engine"`
	ServerVersion string      `json:"server_version"`
	Extensions    []Extension `json:"extensions"`
	Encoding      string      `json:"encoding,omitempty"`
	Bytes         int64       `json:"bytes"`
	Path          string      `json:"path"`
}

type RecoveryBucket struct {
	Name     string `json:"name"`
	Region   string `json:"region"`
	Manifest string `json:"manifest"`
	Path     string `json:"path"`
	Sharded  bool   `json:"sharded"`
}

type RecoveryConfig struct {
	ManifestHash    string  `json:"manifest_hash"`
	SecretsIncluded bool    `json:"secrets_included"`
	GitSHA          *string `json:"git_sha"`
	Image           *string `json:"image"`
	// BuildContext describes the build context of the newest point (BL-401).
	BuildContext *RecoveryBuildContext `json:"build_context,omitempty"`
}

// RecoveryBuildContext is the source archive of a release, a snapshot of its own.
type RecoveryBuildContext struct {
	GitSHA string   `json:"git_sha"`
	Path   string   `json:"path"`
	Tags   []string `json:"tags"`
	Bytes  *int64   `json:"bytes,omitempty"`
}

type NotIncluded struct {
	Name   string `json:"name"`
	Kind   string `json:"kind,omitempty"`
	Reason string `json:"reason"`
}

// ---- application-consistent mode (BL-403) ----

// Consistent is plan.json's "consistent".
type Consistent struct {
	// Scope is "databases" (down for the databases) or "run" (down until after the buckets).
	Scope      string `json:"scope"`
	MaxSeconds int    `json:"max_seconds"`
}

// Maintenance is run.finished's "maintenance".
type Maintenance struct {
	// Status is "down", "refused" or "failed".
	Status  string     `json:"status"`
	Reason  string     `json:"reason,omitempty"`
	DownAt  *time.Time `json:"down_at"`
	UpAt    *time.Time `json:"up_at"`
	Seconds int        `json:"seconds"`
}

// ---- full rotation (BL-403) ----

// RotateRequest names the new prefix of every destination.
type RotateRequest struct {
	Destinations []RotateDestination `json:"destinations"`
}

type RotateDestination struct {
	ID     string `json:"id"`
	Prefix string `json:"prefix"`
}

// RepositoryRotated is the data of repository.rotated.
type RepositoryRotated struct {
	Request      string               `json:"request"`
	Status       string               `json:"status"`
	Revision     *int                 `json:"revision"`
	Destinations []RotatedDestination `json:"destinations"`
	// KeyIDs are the key files the new password got in the old repositories.
	KeyIDs map[string]string `json:"key_ids"`
	Error  *Error            `json:"error"`
}

type RotatedDestination struct {
	ID              string  `json:"id"`
	OldPrefix       string  `json:"old_prefix"`
	NewPrefix       string  `json:"new_prefix"`
	Status          string  `json:"status"`
	RepositoryID    *string `json:"repository_id"`
	RepositoryBytes *int64  `json:"repository_bytes"`
	Snapshots       int     `json:"snapshots"`
	Error           *Error  `json:"error"`
}

// validPrefix keeps a new prefix inside its bucket: letters, digits, dots,
// dashes and underscores, never "." or "..".
func validPrefix(p string) bool {
	if p == "" || len(p) > 100 || p == "." || p == ".." {
		return false
	}
	for _, c := range p {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// ---- change feed (BL-403) ----

// ChangeFeed is plan.json's "change_feed".
type ChangeFeed struct {
	// Items are the bucket items read through the change feed.
	Items []string `json:"items"`
	// FullWeekday is the day (0 Sunday, in the plan's timezone) every item is taken in full.
	FullWeekday int `json:"full_weekday"`
}

// Has reports whether an item is read through the change feed.
func (c *ChangeFeed) Has(item string) bool {
	if c == nil {
		return false
	}
	for _, id := range c.Items {
		if id == item {
			return true
		}
	}
	return false
}

// FeedResult is an item result's "change_feed".
type FeedResult struct {
	// Mode is "full" (the whole bucket was read) or "feed" (only what the log names).
	Mode string `json:"mode"`
	// Reason says why a run read in full: reconcile, first, log_window, log_unreadable, unknown_key, off.
	Reason string `json:"reason,omitempty"`
	// Carried is true when nothing changed and the previous snapshot stands for this point.
	Carried bool `json:"carried"`
	// ShardsCarried counts the shards of a sharded bucket that nothing changed in.
	ShardsCarried int `json:"shards_carried"`
	Changes       int `json:"changes"`
}
