// Package restic runs the pinned restic binary. Credentials reach restic
// only through the environment of each call, never a file or an argument.
package restic

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/brewless/backup/internal/logx"
	"github.com/brewless/backup/internal/scrub"
)

// Host is the hostname of every snapshot (contract "Inside a repository").
const Host = "brewless-backup"

// Bin is the restic binary.
var Bin = "restic"

// Repo is one repository with the credentials to open it.
type Repo struct {
	URL      string   // s3:https://s3.nl-ams.scw.cloud/bucket/prefix or rclone:name:bucket/prefix
	Env      []string // credentials and rclone remote config for this repository
	Options  []string // -o values
	Password string
	CacheDir string
	// FromEnv is set by Copy/InitFrom: the source repository's settings.
}

// Error is a failed restic call, with the scrubbed end of its stderr.
type Error struct {
	Command  string
	ExitCode int
	Stderr   string
}

func (e *Error) Error() string {
	s := strings.TrimSpace(e.Stderr)
	if len(s) > 600 {
		s = s[len(s)-600:]
	}
	return fmt.Sprintf("restic %s exited %d: %s", e.Command, e.ExitCode, s)
}

// Exit codes of restic.
const (
	ExitNoRepository = 10
	ExitLockFailed   = 11
	ExitWrongPass    = 12
	ExitIncomplete   = 3
)

// baseEnv is the part of the process environment a tool may see: no BB_*
// secrets, no AWS_* left over.
func baseEnv() []string {
	keep := []string{"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL", "SSL_CERT_FILE", "SSL_CERT_DIR", "TZ"}
	var out []string
	for _, k := range keep {
		if v, ok := os.LookupEnv(k); ok {
			out = append(out, k+"="+v)
		}
	}
	return out
}

func (r *Repo) env(extra []string) []string {
	env := baseEnv()
	env = append(env, r.Env...)
	env = append(env, "RESTIC_REPOSITORY="+r.URL, "RESTIC_PASSWORD="+r.Password, "RESTIC_PROGRESS_FPS=0.016")
	env = append(env, extra...)
	return env
}

func (r *Repo) globalArgs() []string {
	var a []string
	for _, o := range r.Options {
		a = append(a, "-o", o)
	}
	if r.CacheDir != "" {
		a = append(a, "--cache-dir", r.CacheDir)
	} else {
		a = append(a, "--no-cache")
	}
	return a
}

// Call describes one invocation.
type Call struct {
	Args   []string
	Stdin  io.Reader
	Stdout io.Writer // nil: captured and returned
	Env    []string  // extra environment
	Dir    string
	Quiet  bool // do not log stderr lines (still captured for errors)
}

// Run runs restic with the repository's environment.
func (r *Repo) Run(ctx context.Context, c Call) ([]byte, error) {
	args := append(r.globalArgs(), c.Args...)
	cmd := exec.CommandContext(ctx, Bin, args...)
	cmd.Env = r.env(c.Env)
	cmd.Dir = c.Dir
	cmd.Stdin = c.Stdin
	cmd.WaitDelay = 30 * time.Second
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	var out bytes.Buffer
	if c.Stdout != nil {
		cmd.Stdout = c.Stdout
	} else {
		cmd.Stdout = &out
	}
	tail := &tailBuffer{max: 8 * 1024}
	var sink io.Writer = tail
	if !c.Quiet {
		tw := logx.Tool("restic")
		defer tw.Close()
		sink = io.MultiWriter(tail, tw)
	}
	cmd.Stderr = sink
	logx.L().Debug("restic", "args", scrub.Default.String(strings.Join(c.Args, " ")))
	err := cmd.Run()
	if err != nil {
		code := -1
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
		name := ""
		if len(c.Args) > 0 {
			name = c.Args[0]
		}
		if ctx.Err() != nil {
			return out.Bytes(), fmt.Errorf("restic %s: %w", name, ctx.Err())
		}
		return out.Bytes(), &Error{Command: name, ExitCode: code, Stderr: scrub.Default.String(tail.String())}
	}
	return out.Bytes(), nil
}

type tailBuffer struct {
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = t.b[len(t.b)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.b) }

// IsExit reports a restic error with that exit code.
func IsExit(err error, code int) bool {
	var e *Error
	return errors.As(err, &e) && e.ExitCode == code
}

// Exists reports whether the repository is initialised.
func (r *Repo) Exists(ctx context.Context) (bool, error) {
	_, err := r.Run(ctx, Call{Args: []string{"cat", "config", "--json"}, Quiet: true})
	if err == nil {
		return true, nil
	}
	if IsExit(err, ExitNoRepository) {
		return false, nil
	}
	return false, err
}

// Init makes a repository (format 2).
func (r *Repo) Init(ctx context.Context) error {
	_, err := r.Run(ctx, Call{Args: []string{"init", "--repository-version", "2"}})
	return err
}

// InitFrom makes a repository with the chunker parameters of from, so
// deduplication carries over to copies (contract: secondaries).
func (r *Repo) InitFrom(ctx context.Context, from *Repo) error {
	_, err := r.Run(ctx, Call{
		Args: []string{"init", "--repository-version", "2", "--copy-chunker-params"},
		Env:  from.asFrom(),
	})
	return err
}

// asFrom returns the environment that names this repository as the source
// of copy/init. The source must not use AWS_* variables (see rclone.Remote).
func (r *Repo) asFrom() []string {
	env := append([]string{}, r.Env...)
	env = append(env, "RESTIC_FROM_REPOSITORY="+r.URL, "RESTIC_FROM_PASSWORD="+r.Password)
	return env
}

// Config is the repository's config.
type Config struct {
	Version int    `json:"version"`
	ID      string `json:"id"`
}

// RepoConfig reads the repository id and format version.
func (r *Repo) RepoConfig(ctx context.Context) (*Config, error) {
	out, err := r.Run(ctx, Call{Args: []string{"cat", "config", "--json"}, Quiet: true})
	if err != nil {
		return nil, err
	}
	var c Config
	return &c, json.Unmarshal(out, &c)
}

// Summary is restic backup's summary message.
type Summary struct {
	SnapshotID          string  `json:"snapshot_id"`
	FilesNew            int64   `json:"files_new"`
	FilesChanged        int64   `json:"files_changed"`
	FilesUnmodified     int64   `json:"files_unmodified"`
	DataAdded           int64   `json:"data_added"`
	DataAddedPacked     int64   `json:"data_added_packed"`
	TotalFilesProcessed int64   `json:"total_files_processed"`
	TotalBytesProcessed int64   `json:"total_bytes_processed"`
	TotalDuration       float64 `json:"total_duration"`
}

// Added is the bytes added to the repository after compression.
func (s Summary) Added() int64 {
	if s.DataAddedPacked > 0 {
		return s.DataAddedPacked
	}
	return s.DataAdded
}

func parseSummary(out []byte) (Summary, error) {
	var sum Summary
	found := false
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.Contains(line, []byte(`"summary"`)) {
			continue
		}
		var m struct {
			MessageType string `json:"message_type"`
		}
		if json.Unmarshal(line, &m) == nil && m.MessageType == "summary" {
			if err := json.Unmarshal(line, &sum); err != nil {
				return sum, err
			}
			found = true
		}
	}
	if !found || sum.SnapshotID == "" {
		return sum, errors.New("restic backup wrote no summary")
	}
	return sum, nil
}

func tagArgs(tags []string) []string {
	var a []string
	for _, t := range tags {
		a = append(a, "--tag", t)
	}
	return a
}

// BackupCommand stores the stdout of command as one file. restic fails the
// snapshot when the command exits non-zero, so a broken dump never becomes
// a snapshot. env is passed to restic and from there to the command.
func (r *Repo) BackupCommand(ctx context.Context, filename string, tags []string, env []string, command ...string) (Summary, error) {
	args := []string{"backup", "--json", "--host", Host, "--retry-lock", "10m",
		"--stdin-from-command", "--stdin-filename", filename}
	args = append(args, tagArgs(tags)...)
	args = append(args, "--")
	args = append(args, command...)
	out, err := r.Run(ctx, Call{Args: args, Env: env})
	if err != nil {
		return Summary{}, err
	}
	return parseSummary(out)
}

// BackupReader stores r as one file (small documents such as meta.json).
func (r *Repo) BackupReader(ctx context.Context, filename string, tags []string, in io.Reader) (Summary, error) {
	args := []string{"backup", "--json", "--host", Host, "--retry-lock", "10m", "--stdin", "--stdin-filename", filename}
	args = append(args, tagArgs(tags)...)
	out, err := r.Run(ctx, Call{Args: args, Stdin: in})
	if err != nil {
		return Summary{}, err
	}
	return parseSummary(out)
}

// BackupPaths stores paths relative to dir, so the snapshot holds them at
// /<path> (contract layout).
func (r *Repo) BackupPaths(ctx context.Context, dir string, paths, tags, excludes []string, extra ...string) (Summary, error) {
	args := []string{"backup", "--json", "--host", Host, "--retry-lock", "10m", "--ignore-inode", "--ignore-ctime"}
	args = append(args, tagArgs(tags)...)
	for _, e := range excludes {
		args = append(args, "--exclude", e)
	}
	args = append(args, extra...)
	args = append(args, "--")
	args = append(args, paths...)
	out, err := r.Run(ctx, Call{Args: args, Dir: dir})
	if err != nil && !IsExit(err, ExitIncomplete) {
		return Summary{}, err
	}
	sum, perr := parseSummary(out)
	if perr != nil {
		if err != nil {
			return sum, err
		}
		return sum, perr
	}
	if err != nil {
		// Some files could not be read: a snapshot exists but is incomplete.
		return sum, err
	}
	return sum, nil
}

// Snapshot is one entry of `restic snapshots --json`.
type Snapshot struct {
	ID       string    `json:"id"`
	ShortID  string    `json:"short_id"`
	Time     time.Time `json:"time"`
	Paths    []string  `json:"paths"`
	Tags     []string  `json:"tags"`
	Hostname string    `json:"hostname"`
	Original string    `json:"original"`
}

// Tag returns the value of the first "key:value" tag with that key.
func (s Snapshot) Tag(key string) (string, bool) {
	for _, t := range s.Tags {
		if k, v, ok := strings.Cut(t, ":"); ok && k == key {
			return v, true
		}
	}
	return "", false
}

// HasTag reports a plain tag.
func (s Snapshot) HasTag(tag string) bool {
	for _, t := range s.Tags {
		if t == tag {
			return true
		}
	}
	return false
}

// Snapshots lists snapshots that carry all of the tags.
func (r *Repo) Snapshots(ctx context.Context, tags ...string) ([]Snapshot, error) {
	args := []string{"snapshots", "--json", "--no-lock"}
	if len(tags) > 0 {
		args = append(args, "--tag", strings.Join(tags, ","))
	}
	out, err := r.Run(ctx, Call{Args: args, Quiet: true})
	if err != nil {
		return nil, err
	}
	var s []Snapshot
	if err := json.Unmarshal(out, &s); err != nil {
		return nil, err
	}
	return s, nil
}

// Check runs restic check, reading subset ("1%", "") or all data (readAll).
func (r *Repo) Check(ctx context.Context, subset string, readAll bool) error {
	args := []string{"check", "--retry-lock", "10m"}
	if readAll {
		args = append(args, "--read-data")
	} else if subset != "" {
		args = append(args, "--read-data-subset", subset)
	}
	_, err := r.Run(ctx, Call{Args: args})
	return err
}

// Policy is a forget policy.
type Policy struct {
	Last, Hourly, Daily, Weekly, Monthly, Yearly int
	// Within keeps every snapshot newer than this duration ("37d"); empty keeps none for it.
	Within string
}

// Args returns the keep flags. --keep-last is never below 3 and pinned
// snapshots are always kept (retention safety rule 2).
func (p Policy) Args() []string {
	last := p.Last
	if last < 3 {
		last = 3
	}
	a := []string{"--keep-tag", "pinned", "--keep-last", strconv.Itoa(last)}
	add := func(flag string, n int) {
		if n > 0 {
			a = append(a, flag, strconv.Itoa(n))
		}
	}
	add("--keep-hourly", p.Hourly)
	add("--keep-daily", p.Daily)
	add("--keep-weekly", p.Weekly)
	add("--keep-monthly", p.Monthly)
	add("--keep-yearly", p.Yearly)
	if p.Within != "" {
		a = append(a, "--keep-within", p.Within)
	}
	return a
}

// Forget applies the policy to the snapshots carrying all of tags, as one
// group (--group-by ”), and returns how many were removed. It never prunes.
func (r *Repo) Forget(ctx context.Context, tags []string, p Policy) (int, error) {
	if len(tags) == 0 {
		return 0, errors.New("forget needs a tag selection")
	}
	args := []string{"forget", "--json", "--retry-lock", "10m", "--group-by", "", "--tag", strings.Join(tags, ",")}
	args = append(args, p.Args()...)
	out, err := r.Run(ctx, Call{Args: args})
	if err != nil {
		return 0, err
	}
	var groups []struct {
		Remove []Snapshot `json:"remove"`
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return 0, nil
	}
	if err := json.Unmarshal(lastJSONLine(out), &groups); err != nil {
		return 0, fmt.Errorf("forget output: %w", err)
	}
	n := 0
	for _, g := range groups {
		n += len(g.Remove)
	}
	return n, nil
}

func lastJSONLine(out []byte) []byte {
	lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		l := bytes.TrimSpace(lines[i])
		if len(l) > 0 && (l[0] == '[' || l[0] == '{') {
			return l
		}
	}
	return out
}

// Prune removes unreferenced data (maintain only).
func (r *Repo) Prune(ctx context.Context) error {
	_, err := r.Run(ctx, Call{Args: []string{"prune", "--retry-lock", "10m"}})
	return err
}

// ChangeTags adds and removes plain tags on the snapshots that carry all
// of sel. restic writes a new snapshot file for each and deletes the old
// one, so this is a delete: maintain only (pin and unpin).
func (r *Repo) ChangeTags(ctx context.Context, sel, add, remove []string) error {
	if len(sel) == 0 {
		return errors.New("a tag change needs a tag selection")
	}
	args := []string{"tag", "--retry-lock", "10m", "--tag", strings.Join(sel, ",")}
	for _, t := range add {
		args = append(args, "--add", t)
	}
	for _, t := range remove {
		args = append(args, "--remove", t)
	}
	_, err := r.Run(ctx, Call{Args: args})
	return err
}

// Unlock removes every lock, also a fresh one of another host
// (--remove-all). Only after a takeover: the overlap guard has proved that
// no run of this environment is alive (contract "The overlap guard"), and
// restic itself counts a lock of another host as stale only after 30 minutes.
func (r *Repo) Unlock(ctx context.Context) error {
	_, err := r.Run(ctx, Call{Args: []string{"unlock", "--remove-all"}})
	return err
}

// Copy copies the snapshots that carry all of tags (or the given ids) from
// from into r; restic skips snapshots that are already there.
func (r *Repo) Copy(ctx context.Context, from *Repo, tags []string, ids ...string) error {
	args := []string{"copy", "--retry-lock", "10m"}
	if len(tags) > 0 {
		args = append(args, "--tag", strings.Join(tags, ","))
	}
	args = append(args, ids...)
	_, err := r.Run(ctx, Call{Args: args, Env: from.asFrom()})
	return err
}

// Dump writes one file of a snapshot to w; with archive, a directory as tar.
func (r *Repo) Dump(ctx context.Context, snapshot, path string, w io.Writer, archive bool) error {
	args := []string{"dump", "--no-lock"}
	if archive {
		args = append(args, "--archive", "tar")
	}
	args = append(args, snapshot, path)
	_, err := r.Run(ctx, Call{Args: args, Stdout: w, Quiet: true})
	return err
}

// Restore restores a snapshot (or parts with includes) into target.
func (r *Repo) Restore(ctx context.Context, snapshot, target string, includes []string) error {
	// Extended attributes are never restored: a bucket's objects have none
	// of their own, and a FUSE mount can report the host's (SELinux labels)
	// that a restore cannot set.
	args := []string{"restore", "--no-lock", "--exclude-xattr", "*", "--target", target}
	for _, i := range includes {
		args = append(args, "--include", i)
	}
	args = append(args, snapshot)
	_, err := r.Run(ctx, Call{Args: args})
	return err
}

// Key is one key file.
type Key struct {
	ID      string `json:"id"`
	Current bool   `json:"current"`
	Created string `json:"created"`
}

// Keys lists the key files.
func (r *Repo) Keys(ctx context.Context) ([]Key, error) {
	out, err := r.Run(ctx, Call{Args: []string{"key", "list", "--json", "--no-lock"}, Quiet: true})
	if err != nil {
		return nil, err
	}
	var k []Key
	return k, json.Unmarshal(out, &k)
}

// KeyAdd adds a key file with password, read by restic from stdin, and
// returns its full id. The password is never written to disk.
func (r *Repo) KeyAdd(ctx context.Context, password string) (string, error) {
	before, err := r.Keys(ctx)
	if err != nil {
		return "", err
	}
	if _, err := r.Run(ctx, Call{
		Args:  []string{"key", "add", "--new-password-file", "/dev/stdin", "--host", Host},
		Stdin: strings.NewReader(password + "\n"),
	}); err != nil {
		return "", err
	}
	after, err := r.Keys(ctx)
	if err != nil {
		return "", err
	}
	have := map[string]bool{}
	for _, k := range before {
		have[k.ID] = true
	}
	for _, k := range after {
		if !have[k.ID] {
			return k.ID, nil
		}
	}
	return "", errors.New("restic key add made no new key")
}

// CurrentKey returns the id of the key the password opened.
func (r *Repo) CurrentKey(ctx context.Context) (string, error) {
	keys, err := r.Keys(ctx)
	if err != nil {
		return "", err
	}
	for _, k := range keys {
		if k.Current {
			return k.ID, nil
		}
	}
	return "", errors.New("no current key")
}

// KeyRemove removes a key file. restic refuses the current key.
func (r *Repo) KeyRemove(ctx context.Context, id string) error {
	_, err := r.Run(ctx, Call{Args: []string{"key", "remove", id}})
	return err
}

// RawSize is the repository's stored size (stats --mode raw-data).
func (r *Repo) RawSize(ctx context.Context) (int64, error) {
	out, err := r.Run(ctx, Call{Args: []string{"stats", "--json", "--no-lock", "--mode", "raw-data"}, Quiet: true})
	if err != nil {
		return 0, err
	}
	var s struct {
		TotalSize int64 `json:"total_size"`
	}
	return s.TotalSize, json.Unmarshal(lastJSONLine(out), &s)
}

// Version returns restic's version ("0.20.0").
func Version(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, Bin, "version").Output()
	if err != nil {
		return "", err
	}
	f := strings.Fields(string(out))
	if len(f) >= 2 {
		return f[1], nil
	}
	return "", errors.New("unexpected restic version output")
}

// LayoutPath returns a snapshot path relative to the repository layout
// ("db/x.sql", "buckets/b", "manifest/b.jsonl", "config"): restic records
// the absolute path of what it read, the tree holds the relative one.
func LayoutPath(p string) string {
	p = "/" + strings.TrimPrefix(p, "/")
	best := -1
	for _, top := range []string{"/db/", "/buckets/", "/manifest/", "/config"} {
		if i := strings.LastIndex(p, top); i >= 0 && (best < 0 || i < best) {
			best = i
		}
	}
	if best < 0 {
		return strings.TrimPrefix(p, "/")
	}
	return strings.TrimPrefix(p[best:], "/")
}

// Name returns the database or bucket name a snapshot is of.
func (s Snapshot) Name() string {
	for _, p := range s.Paths {
		lp := LayoutPath(p)
		switch {
		case strings.HasPrefix(lp, "db/"):
			n := strings.TrimPrefix(lp, "db/")
			for _, suf := range []string{".meta.json", ".pre-restore.sql", ".sql", ".dump"} {
				n = strings.TrimSuffix(n, suf)
			}
			return n
		case strings.HasPrefix(lp, "buckets/"):
			return strings.SplitN(strings.TrimPrefix(lp, "buckets/"), "/", 2)[0]
		case strings.HasPrefix(lp, "config"):
			return "configuration"
		case strings.HasPrefix(lp, "build/"):
			return "build"
		}
	}
	return ""
}
