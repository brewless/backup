package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/brewless/backup/internal/rclone"
	"github.com/brewless/backup/internal/scrub"
)

// Env is the runner's configuration from the BB_* variables (contract
// "Environment") plus the mounted secret files.
type Env struct {
	Organisation string
	Environment  string
	Region       string
	ProjectID    string
	StateBucket  string
	StateRegion  string
	StatePrefix  string
	AccessKey    string
	SecretKey    string
	// RepositoryPassword is the runner key; empty on the very first run.
	RepositoryPassword string
	// RunnerKeySecretID is the runner key secret's id
	// (BB_RUNNER_KEY_SECRET_ID). The runner reads and writes its key only
	// by this id and never lists secrets: a list names no secret, so the
	// runner's Secret Manager condition refuses it.
	RunnerKeySecretID string
	// Principal is the IAM application the job's key belongs to
	// (BB_PRINCIPAL), the user name for Serverless SQL. The control plane
	// knows it; looking it up takes IAM rights the key does not have.
	// Empty: the runner asks IAM, as before.
	Principal     string
	WebhookURL    string
	WebhookSecret string
	Deadline      time.Time
	JobRunID      string

	SecretsDir string // /secrets
	WorkDir    string

	// Development and test overrides (never set by the control plane):
	// BB_DEV_S3_ENDPOINT replaces https://s3.<region>.scw.cloud for the
	// state bucket and the sources; BB_DEV_SCW_API replaces the API base.
	S3Endpoint string
	APIBase    string
	S3Insecure bool
	// BB_DEV_WEBHOOK_DELAYS ("1s,2s") replaces the contract's retry delays.
	WebhookDelays []time.Duration
	// PruneWeekday is maintain's weekly day (PruneWeekday, Sunday);
	// BB_DEV_PRUNE_WEEKDAY (0 Sunday … 6 Saturday) replaces it in tests.
	PruneWeekday time.Weekday

	getenv func(string) string
}

// Creds is an access key pair.
type Creds struct {
	AccessKey string
	SecretKey string
}

// DBCreds is the content of /secrets/db/<id>: the contract's {"user","password"}.
// host, port and sslmode are optional and only used for databases outside
// Scaleway's API (tests, the Instance fallback).
type DBCreds struct {
	User     string `json:"user"`
	Password string `json:"password"`
	Host     string `json:"host,omitempty"`
	Port     int    `json:"port,omitempty"`
	SSLMode  string `json:"sslmode,omitempty"`
}

// ConfigError is a missing variable or secret (exit 5).
type ConfigError struct{ Msg string }

func (e *ConfigError) Error() string { return e.Msg }

// LoadEnv reads the environment. Missing required variables are a ConfigError.
func LoadEnv(getenv func(string) string) (*Env, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	e := &Env{
		Organisation:      getenv("BB_ORGANISATION"),
		Environment:       strings.ToLower(getenv("BB_ENVIRONMENT")),
		Region:            getenv("BB_REGION"),
		ProjectID:         getenv("BB_PROJECT_ID"),
		RunnerKeySecretID: strings.TrimSpace(getenv("BB_RUNNER_KEY_SECRET_ID")),
		Principal:         strings.TrimSpace(getenv("BB_PRINCIPAL")),
		StateBucket:       getenv("BB_STATE_BUCKET"),
		StateRegion:       getenv("BB_STATE_REGION"),
		StatePrefix:       getenv("BB_STATE_PREFIX"),
		AccessKey:         getenv("BB_ACCESS_KEY"),
		SecretKey:         getenv("BB_SECRET_KEY"),
		WebhookURL:        getenv("BB_WEBHOOK_URL"),
		WebhookSecret:     getenv("BB_WEBHOOK_SECRET"),
		SecretsDir:        "/secrets",
		WorkDir:           "/var/lib/brewless-backup",
		S3Endpoint:        getenv("BB_DEV_S3_ENDPOINT"),
		PruneWeekday:      PruneWeekday,
		APIBase:           getenv("BB_DEV_SCW_API"),
		getenv:            getenv,
	}
	if v := getenv("BB_DEV_SECRETS_DIR"); v != "" {
		e.SecretsDir = v
	}
	if v := getenv("BB_DEV_WORK_DIR"); v != "" {
		e.WorkDir = v
	}
	if v := getenv("BB_DEV_RCLONE_DIR_CACHE"); v != "" {
		rclone.DirCacheTime = v // measurements of mount memory (T10)
	}
	if v := getenv("BB_DEV_DB_SSLMODE"); v != "" {
		EnvironmentSSLMode = v // test databases without TLS
	}
	if v := getenv("BB_DEV_PG_FORMAT"); v != "" {
		DumpFormat = v // measurements of the dump format (ADR 0020, T6)
	}
	if v := getenv("BB_DEV_PRUNE_WEEKDAY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 6 {
			return e, &ConfigError{"BB_DEV_PRUNE_WEEKDAY is not 0–6"}
		}
		e.PruneWeekday = time.Weekday(n)
	}
	if v := getenv("BB_DEV_WEBHOOK_DELAYS"); v != "" {
		e.WebhookDelays = []time.Duration{}
		for _, part := range strings.Split(v, ",") {
			if d, err := time.ParseDuration(strings.TrimSpace(part)); err == nil {
				e.WebhookDelays = append(e.WebhookDelays, d)
			}
		}
	}
	for _, k := range []string{"SCW_JOB_RUN_ID", "SCW_SLS_JOB_RUN_ID", "JOB_RUN_ID"} {
		if v := getenv(k); v != "" {
			e.JobRunID = v
			break
		}
	}
	scrub.Default.Add(e.SecretKey, e.WebhookSecret)

	var missing []string
	need := map[string]string{
		"BB_ENVIRONMENT": e.Environment, "BB_REGION": e.Region, "BB_STATE_BUCKET": e.StateBucket,
		"BB_STATE_REGION": e.StateRegion, "BB_ACCESS_KEY": e.AccessKey, "BB_SECRET_KEY": e.SecretKey,
		"BB_WEBHOOK_URL": e.WebhookURL, "BB_WEBHOOK_SECRET": e.WebhookSecret,
	}
	for _, k := range []string{"BB_ENVIRONMENT", "BB_REGION", "BB_STATE_BUCKET", "BB_STATE_REGION", "BB_ACCESS_KEY", "BB_SECRET_KEY", "BB_WEBHOOK_URL", "BB_WEBHOOK_SECRET"} {
		if need[k] == "" {
			missing = append(missing, k)
		}
	}
	if e.StatePrefix == "" {
		e.StatePrefix = e.Environment + "/"
	}
	if v := getenv("BB_DEADLINE"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return e, &ConfigError{"BB_DEADLINE is not RFC 3339"}
		}
		e.Deadline = t
	}
	// The runner key: the mounted file first, then the variable.
	if b, err := os.ReadFile(filepath.Join(e.SecretsDir, "repository")); err == nil {
		e.RepositoryPassword = strings.TrimSpace(string(b))
	} else {
		e.RepositoryPassword = strings.TrimSpace(getenv("BB_REPOSITORY_PASSWORD"))
	}
	// The control plane makes the secret with one blank version (Scaleway
	// cannot mount a secret without one); anything shorter than a key is
	// that blank version, so this is the very first run.
	if len(e.RepositoryPassword) < MinRunnerKeyLength {
		e.RepositoryPassword = ""
	}
	scrub.Default.Add(e.RepositoryPassword)
	if len(missing) > 0 {
		return e, &ConfigError{"missing variables: " + strings.Join(missing, ", ")}
	}
	return e, nil
}

// Dest returns the credentials of a secondary destination
// (BB_DEST_<ULID>_ACCESS_KEY / _SECRET_KEY, ULID in either case).
func (e *Env) Dest(id string) (Creds, bool) {
	for _, u := range []string{strings.ToUpper(id), strings.ToLower(id)} {
		a, s := e.getenv("BB_DEST_"+u+"_ACCESS_KEY"), e.getenv("BB_DEST_"+u+"_SECRET_KEY")
		if a != "" && s != "" {
			scrub.Default.Add(s)
			return Creds{a, s}, true
		}
	}
	return Creds{}, false
}

// DB reads /secrets/db/<id>.
func (e *Env) DB(id string) (*DBCreds, error) {
	b, err := os.ReadFile(filepath.Join(e.SecretsDir, "db", id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no database secret mounted at %s/db/%s", e.SecretsDir, id)
	}
	if err != nil {
		return nil, err
	}
	var c DBCreds
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("database secret for %s is not {\"user\",\"password\"} JSON", id)
	}
	if c.User == "" || c.Password == "" {
		return nil, fmt.Errorf("database secret for %s lacks user or password", id)
	}
	scrub.Default.Add(c.Password)
	return &c, nil
}

// S3EndpointFor is the S3 endpoint of a Scaleway region (or the dev override).
func (e *Env) S3EndpointFor(region string) string {
	if e.S3Endpoint != "" {
		return e.S3Endpoint
	}
	return "https://s3." + region + ".scw.cloud"
}
