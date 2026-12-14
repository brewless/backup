package runner

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/brewless/backup/internal/bucket"
	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/db"
	"github.com/brewless/backup/internal/ids"
	"github.com/brewless/backup/internal/keys"
	"github.com/brewless/backup/internal/rclone"
	"github.com/brewless/backup/internal/restic"
	"github.com/brewless/backup/internal/s3"
	"github.com/brewless/backup/internal/scrub"
	"github.com/brewless/backup/internal/scw"
)

// RunRequest is `run <kind> --request <id>` and `maintain --request <id>`
// (kind ""; read from the request): read and check the request, do it,
// report, delete the request. The kinds that delete or replace repository
// files (contract.MaintainRequests) run only under maintain, as the prune
// identity; every other kind only under run.
func (r *Runner) RunRequest(ctx context.Context, kind, requestID string) int {
	fin := contract.RunFinished{Command: r.Command, StartedAt: r.Started}
	raw, err := r.Store.RequestRaw(ctx, requestID)
	if err != nil {
		fin.Status, fin.Error = contract.StatusFailed, cerr(contract.ErrPlan, fmt.Errorf("reading request %s: %w", requestID, err))
		return r.Finish(ctx, fin, nil, nil)
	}
	if kind == "" {
		if kind, err = contract.RequestKind(raw); err != nil {
			fin.Status, fin.Error = contract.StatusFailed, cerr(contract.ErrPlan, err)
			return r.Finish(ctx, fin, nil, nil)
		}
	}
	if contract.MaintainRequests[kind] != (r.Command == "maintain") {
		fin.Status, fin.Error = contract.StatusFailed, &contract.Error{Code: contract.ErrPlan,
			Message: fmt.Sprintf("a %s request does not run under %s", kind, r.Command)}
		return r.Finish(ctx, fin, nil, nil)
	}
	req, err := contract.ParseRequest(raw, r.Env.Environment, kind)
	if errors.Is(err, contract.ErrUnsafePath) {
		_ = r.Store.DeleteRequest(ctx, requestID)
		return r.refuseAfterBegin(ctx, &Refused{Reason: "invalid_request", Err: err})
	}
	if err != nil {
		fin.Status, fin.Error = contract.StatusFailed, cerr(contract.ErrPlan, err)
		return r.Finish(ctx, fin, nil, nil)
	}
	if req.ID != requestID {
		fin.Status, fin.Error = contract.StatusFailed, &contract.Error{Code: contract.ErrPlan, Message: "request id does not match its file name"}
		return r.Finish(ctx, fin, nil, nil)
	}
	if r.Now().After(req.ExpiresAt) {
		_ = r.Store.DeleteRequest(ctx, requestID)
		return r.refuseAfterBegin(ctx, &Refused{Reason: "expired_request", Err: fmt.Errorf("request %s expired at %s", requestID, req.ExpiresAt.Format(time.RFC3339))})
	}
	var extra []contract.Report
	var status string
	var runErr *contract.Error
	switch kind {
	case contract.RequestRestore:
		rep := r.restore(ctx, req)
		extra = append(extra, r.report(contract.EventRestoreFinished, rep))
		status, runErr = rep.Status, rep.Error
	case contract.RequestDump:
		rep := r.dump(ctx, req)
		extra = append(extra, r.report(contract.EventRestoreFinished, rep))
		status, runErr = rep.Status, rep.Error
	case contract.RequestRestoreTest:
		rep := r.restoreTest(ctx, req)
		extra = append(extra, r.report(contract.EventRestoreTested, rep))
		status, runErr = rep.Status, rep.Error
	case contract.RequestTestDestination:
		rep := r.testDestination(ctx, req.TestDestination.Destination)
		extra = append(extra, r.report(contract.EventDestinationTested, rep))
		status, runErr = okStatus(rep.OK), rep.Error
	case contract.RequestRecoveryKey:
		status, runErr = r.recoveryKey(ctx, req)
	case contract.RequestRotateKey:
		rep := r.rotateKey(ctx, req)
		extra = append(extra, r.report(contract.EventKeyRotated, rep))
		status, runErr = contract.StatusSuccessful, rep.Error
		if rep.Error != nil {
			status = contract.StatusFailed
		}
	case contract.RequestRotate:
		// A full rotation (rotate.go, BL-403).
		rep := r.rotate(ctx, req)
		extra = append(extra, r.report(contract.EventRepositoryRotated, rep))
		status, runErr = rep.Status, rep.Error
	case contract.RequestPin, contract.RequestUnpin:
		var rep contract.PointTagged
		status, runErr, rep = r.pin(ctx, req, kind == contract.RequestPin)
		extra = append(extra, r.report(contract.EventPointTagged, rep))
	case contract.RequestRemoveKey:
		rep := r.removeKey(ctx, req)
		extra = append(extra, r.report(contract.EventKeyRemoved, rep))
		status = contract.StatusSuccessful
		if rep.Error != nil {
			status, runErr = contract.StatusFailed, rep.Error
			if len(rep.KeyIDs) > 0 {
				status = contract.StatusPartial
			}
		}
	}
	if err := r.Store.DeleteRequest(ctx, requestID); err != nil {
		r.log().Warn("could not delete the request file", "request", requestID, "error", err.Error())
	}
	fin.Status, fin.Error = status, runErr
	return r.Finish(ctx, fin, extra, nil)
}

func okStatus(ok bool) string {
	if ok {
		return contract.StatusSuccessful
	}
	return contract.StatusFailed
}

// refuseAfterBegin ends a run that had already taken the guard.
func (r *Runner) refuseAfterBegin(ctx context.Context, ref *Refused) int {
	r.stopHeartbeat()
	r.stmu.Lock()
	r.status.Running = nil
	r.stmu.Unlock()
	r.writeStatus(ctx)
	return r.ReportRefused(ctx, ref)
}

// ---- restore ----

func (r *Runner) pointSnapshots(ctx context.Context, repo *restic.Repo, point, item string) ([]restic.Snapshot, error) {
	run := strings.TrimPrefix(point, "run:")
	snaps, err := repo.Snapshots(ctx, "run:"+run, "item:"+item)
	if err != nil {
		return nil, err
	}
	// What the change feed carried into this point (changefeed.go).
	if done, cerr := r.completePoint(ctx, repo, point, item, snaps); cerr == nil {
		snaps = done
	}
	if len(snaps) == 0 {
		return nil, fmt.Errorf("no snapshots of item %s in recovery point %s", item, point)
	}
	return snaps, nil
}

// ofKind keeps the snapshots with tag kind:<kind>.
func ofKind(snaps []restic.Snapshot, kind string) []restic.Snapshot {
	var out []restic.Snapshot
	for _, s := range snaps {
		if k, _ := s.Tag("kind"); k == kind {
			out = append(out, s)
		}
	}
	return out
}

// ofDatabase keeps the snapshots of one database of an item with databases
// "all" (tag db:<database>, BL-398). Such an item needs the database named;
// any other item has no db: tags and must not name one.
func ofDatabase(snaps []restic.Snapshot, database string) ([]restic.Snapshot, error) {
	tagged := false
	var out []restic.Snapshot
	for _, s := range snaps {
		name, ok := s.Tag("db")
		tagged = tagged || ok
		if ok && name == database {
			out = append(out, s)
		}
	}
	switch {
	case !tagged && database == "":
		return snaps, nil
	case !tagged:
		return nil, fmt.Errorf("the item holds one database; database %q cannot be named", database)
	case database == "":
		return nil, errors.New("the item holds every database of an instance; name the database to restore")
	case len(out) == 0:
		return nil, fmt.Errorf("the recovery point has no snapshot of database %q", database)
	}
	return out, nil
}

func find(snaps []restic.Snapshot, key, value string) *restic.Snapshot {
	for i := range snaps {
		if v, ok := snaps[i].Tag(key); ok && v == value {
			return &snaps[i]
		}
	}
	return nil
}

func (r *Runner) restore(ctx context.Context, req *contract.Request) contract.RestoreFinished {
	rq := req.Restore
	out := contract.RestoreFinished{Request: req.ID, Status: contract.StatusFailed, Target: rq.Target}
	fail := func(code string, err error) contract.RestoreFinished {
		out.Error = cerr(code, err)
		r.log().Error("restore failed", "error", out.Error.Message)
		return out
	}
	_, repo, err := r.repoFor(ctx, rq.Destination, rq.Repository)
	if err != nil {
		code := contract.ErrPlan
		if errors.Is(err, errForeignKey) {
			code = contract.ErrSecretMissing
		} else if repo == nil && rq.Repository == nil && r.hasDestination(rq.Destination) {
			code = contract.ErrConfig
		}
		return fail(code, err)
	}
	snaps, err := r.pointSnapshots(ctx, repo, rq.Point, rq.Item)
	if err != nil {
		return fail(classifyDest(err, contract.ErrPlan), err)
	}
	if snaps, err = ofDatabase(snaps, rq.Database); err != nil {
		return fail(contract.ErrPlan, err)
	}
	r.SetItem("restore " + rq.Target.Name)
	// The target kind says what happens; the snapshot has to fit it.
	want := map[string]string{
		contract.TargetBucket:               contract.KindBucket,
		contract.TargetServerlessDatabase:   contract.KindDatabase,
		contract.TargetManagedDatabase:      contract.KindDatabase,
		contract.TargetEnvironmentVariables: contract.KindConfig,
	}[rq.Target.Kind]
	// The environment's ULID is the item of the configuration and of the
	// build context alike (BL-401): keep the snapshots of the wanted kind.
	if fit := ofKind(snaps, want); len(fit) > 0 {
		snaps = fit
	}
	kind, _ := snaps[0].Tag("kind")
	if rq.Target.Kind == contract.TargetConfiguration {
		return fail(contract.ErrPlan, errors.New("a configuration restore is a dump of config/env-snapshot.json, applied by the control plane"))
	}
	if want == "" || kind != want {
		return fail(contract.ErrPlan, fmt.Errorf("a %s snapshot cannot be restored to a %s target", kind, rq.Target.Kind))
	}
	if rq.Apply && rq.Target.Kind != contract.TargetEnvironmentVariables {
		return fail(contract.ErrPlan, errors.New("apply is only for an environment_variables target"))
	}
	switch rq.Target.Kind {
	case contract.TargetEnvironmentVariables:
		return r.restoreVariables(ctx, repo, snaps, rq, out)
	case contract.TargetBucket:
		return r.restoreBucket(ctx, repo, snaps, rq, out)
	default:
		item, _ := r.Plan.Item(rq.Item)
		return r.restoreDatabase(ctx, repo, snaps, item, req, out)
	}
}

// restoreVariables compares the snapshot's config/env.dotenv with the newest
// revision of the environment's secret (target.external_id) and reports the
// key names that differ. With apply it writes a new revision in which every
// chosen name takes the snapshot's value (or is removed when the snapshot
// lacks it) and every other name keeps today's value; when the secret moved
// past the compared revision it refuses with stale and writes nothing.
// Values never leave the job: not in a report, not in a log.
func (r *Runner) restoreVariables(ctx context.Context, repo *restic.Repo, snaps []restic.Snapshot, rq *contract.RestoreRequest, out contract.RestoreFinished) contract.RestoreFinished {
	fail := func(code string, err error) contract.RestoreFinished {
		out.Error = cerr(code, err)
		r.log().Error("restore failed", "error", out.Error.Message)
		return out
	}
	snap := snaps[0]
	if len(snap.Paths) == 0 {
		return fail(contract.ErrPlan, errors.New("the configuration snapshot has no paths"))
	}
	var saved bytes.Buffer
	if err := repo.Dump(ctx, snap.ID, "/"+restic.LayoutPath(snap.Paths[0])+"/env.dotenv", &saved, false); err != nil {
		if strings.Contains(err.Error(), "not found") || strings.Contains(err.Error(), "cannot") {
			return fail(contract.ErrPlan, errors.New("this recovery point holds no variables (the plan had secrets switched off)"))
		}
		return fail(classifyDest(err, contract.ErrInternal), err)
	}
	registerDotenv(saved.Bytes())

	secretID := rq.Target.ExternalID
	if secretID == "" {
		return fail(contract.ErrPlan, errors.New("the variables target names no secret (external_id)"))
	}
	current, rev, err := r.API.AccessSecretRevision(ctx, r.Env.Region, secretID, "latest")
	if err != nil {
		code := contract.ErrSecretMissing
		if scw.IsDenied(err) {
			code = contract.ErrSourceDenied
		}
		return fail(code, fmt.Errorf("reading the environment's secret: %w", err))
	}
	registerDotenv(current)

	diff := DiffDotenv(current, saved.Bytes())
	diff.Revision = rev
	out.Variables = &diff
	if rq.Apply {
		if rev > rq.Revision {
			return fail(contract.ErrStale, fmt.Errorf("the environment's secret is at revision %d, newer than the compared revision %d; nothing was written", rev, rq.Revision))
		}
		data := MergeDotenv(current, saved.Bytes(), rq.Names)
		newRev, err := r.API.CreateSecretVersion(ctx, r.Env.Region, secretID, data)
		if err != nil {
			code := contract.ErrInternal
			if scw.IsDenied(err) {
				code = contract.ErrDestinationDenied
			}
			return fail(code, fmt.Errorf("writing the new revision of the environment's secret: %w", err))
		}
		sum := sha256.Sum256(data)
		diff.Applied, diff.Revision, diff.Checksum = true, newRev, hex.EncodeToString(sum[:])
		diff.Keys = []string{}
		for k := range parseDotenv(data) {
			if envKeyRe.MatchString(k) {
				diff.Keys = append(diff.Keys, k)
			}
		}
		sort.Strings(diff.Keys)
		r.log().Info("variables restored as a new secret revision", "revision", newRev, "names", len(rq.Names))
	}
	out.Objects = 1
	out.Status = contract.StatusSuccessful
	r.log().Info("variables compared", "revision", rev, "added", len(diff.Added), "removed", len(diff.Removed), "changed", len(diff.Changed), "applied", diff.Applied)
	return out
}

// MergeDotenv builds the new revision: today's dotenv line by line, where a
// chosen name takes the snapshot's line (or is dropped when the snapshot
// lacks it), followed by the chosen names only the snapshot has, in the
// snapshot's order. Every other line, comments included, stays as it is.
func MergeDotenv(current, snapshot []byte, names []string) []byte {
	chosen := map[string]bool{}
	for _, n := range names {
		chosen[n] = true
	}
	snapLines := map[string]string{}
	var snapOrder []string
	for _, line := range strings.Split(string(snapshot), "\n") {
		if k, ok := dotenvKey(line); ok {
			if _, seen := snapLines[k]; !seen {
				snapOrder = append(snapOrder, k)
			}
			snapLines[k] = strings.TrimSuffix(line, "\r")
		}
	}
	var out []string
	done := map[string]bool{}
	for _, line := range strings.Split(strings.TrimRight(string(current), "\n"), "\n") {
		k, ok := dotenvKey(line)
		if !ok || !chosen[k] {
			out = append(out, line)
			continue
		}
		if done[k] {
			continue
		}
		done[k] = true
		if sl, ok := snapLines[k]; ok {
			out = append(out, sl)
		}
	}
	for _, k := range snapOrder {
		if chosen[k] && !done[k] {
			out = append(out, snapLines[k])
		}
	}
	for len(out) > 0 && out[0] == "" {
		out = out[1:]
	}
	return []byte(strings.Join(out, "\n") + "\n")
}

// dotenvKey returns the name a dotenv line sets, if it sets one.
func dotenvKey(line string) (string, bool) {
	t := strings.TrimSpace(line)
	if t == "" || strings.HasPrefix(t, "#") {
		return "", false
	}
	k, _, ok := strings.Cut(t, "=")
	if !ok {
		return "", false
	}
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(k), "export ")), true
}

var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// parseDotenv returns key → raw value. Comments, blank lines and an
// `export ` prefix are skipped; a later line wins over an earlier one.
func parseDotenv(data []byte) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(k), "export "))
		m[k] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	return m
}

// DiffDotenv compares the current variables with the snapshot's, by key
// name: added are in the snapshot only (a restore adds them back), removed
// are in the current revision only, changed differ in value. Names that are
// not valid variable names are left out of the report.
func DiffDotenv(current, snapshot []byte) contract.VariablesDiff {
	cur, snap := parseDotenv(current), parseDotenv(snapshot)
	d := contract.VariablesDiff{Added: []string{}, Removed: []string{}, Changed: []string{}}
	for k, v := range snap {
		if !envKeyRe.MatchString(k) {
			continue
		}
		if cv, ok := cur[k]; !ok {
			d.Added = append(d.Added, k)
		} else if cv != v {
			d.Changed = append(d.Changed, k)
		}
	}
	for k := range cur {
		if _, ok := snap[k]; !ok && envKeyRe.MatchString(k) {
			d.Removed = append(d.Removed, k)
		}
	}
	sort.Strings(d.Added)
	sort.Strings(d.Removed)
	sort.Strings(d.Changed)
	return d
}

func (r *Runner) restoreDatabase(ctx context.Context, repo *restic.Repo, snaps []restic.Snapshot, item contract.Item, req *contract.Request, out contract.RestoreFinished) contract.RestoreFinished {
	rq := req.Restore
	fail := func(code string, err error) contract.RestoreFinished {
		out.Error = cerr(code, err)
		r.log().Error("restore failed", "error", out.Error.Message)
		return out
	}
	dump, err := r.readDump(ctx, repo, snaps, item)
	if err != nil {
		return fail(contract.ErrPlan, err)
	}
	t := rq.Target
	conn, code, err := r.targetConn(ctx, t, item, dump.Engine)
	if err != nil {
		return fail(code, err)
	}
	if rq.Overwrite {
		// A fresh snapshot of the target before anything is written to it.
		r.log().Info("overwrite: taking a snapshot of the target first", "target", t.Name)
		tags := []string{"bb", "env:" + r.Env.Environment, "run:" + r.RunID, "item:" + rq.Item, "kind:database", "part:data", "pre-restore"}
		var cmd []string
		var env []string
		if dump.Engine == "mysql" {
			cmd, env = db.MariaDBDumpCommand(conn), db.MySQLEnv(conn)
		} else {
			cmd, env = db.PGDumpCommand(db.FormatPlain), db.PGEnv(conn)
		}
		if _, err := repo.BackupCommand(ctx, "db/"+t.Name+".pre-restore.sql", tags, env, cmd...); err != nil {
			return fail(contract.ErrDumpFailed, fmt.Errorf("snapshot of the target before overwriting: %w", err))
		}
	}
	n, code, err := r.loadDump(ctx, repo, dump, conn)
	if err != nil {
		return fail(code, err)
	}
	out.Bytes = n
	out.Objects = 1
	out.Status = contract.StatusSuccessful
	r.log().Info("database restored", "target", t.Name, "bytes", n)
	return out
}

// dbDump is a database of a recovery point: its data snapshot, and the
// meta written next to it when there is one.
type dbDump struct {
	Data    *restic.Snapshot
	Name    string
	Engine  string
	Meta    db.Meta
	HasMeta bool
}

// readDump finds the data snapshot of a database in the point's snapshots
// and reads its meta. The engine is the plan item's, else the meta's, else
// PostgreSQL.
func (r *Runner) readDump(ctx context.Context, repo *restic.Repo, snaps []restic.Snapshot, item contract.Item) (dbDump, error) {
	data := find(snaps, "part", "data")
	if data == nil {
		return dbDump{}, errors.New("the recovery point has no data snapshot for this database")
	}
	d := dbDump{Data: data, Name: nameOf(*data), Engine: item.Engine}
	if m := find(snaps, "part", "meta"); m != nil {
		var buf bytes.Buffer
		if err := repo.Dump(ctx, m.ID, "/db/"+d.Name+".meta.json", &buf, false); err == nil {
			if jsonUnmarshal(buf.Bytes(), &d.Meta) == nil {
				d.HasMeta = true
			}
			if d.Engine == "" {
				d.Engine = d.Meta.Engine
			}
		}
	}
	if d.Engine == "" {
		d.Engine = "postgresql"
	}
	return d, nil
}

// targetConn signs in to a restore target: as the application from the
// environment's secret, or as the target's own credentials (iam, secret).
func (r *Runner) targetConn(ctx context.Context, t contract.Target, item contract.Item, engine string) (db.Conn, string, error) {
	region := t.Region
	if region == "" {
		region = item.Region
	}
	database := t.Database
	if database == "" {
		database = item.Database
	}
	creds := t.Credentials
	switch {
	case creds == "" && t.Secret != "":
		creds = "environment"
	case creds == "" && t.Kind == contract.KindServerlessDatabase:
		creds = "iam"
	}
	connKind := t.Kind
	if t.Kind == contract.TargetManagedDatabase {
		connKind = contract.KindDatabase
	}
	var conn db.Conn
	var err error
	if creds == "environment" {
		conn, err = r.environmentConn(ctx, t, region, database, engine)
	} else {
		// The target's secret is mounted by the target's own id.
		conn, err = r.dbConn(ctx, t.ID, connKind, region, t.ExternalID, creds, database, engine)
	}
	if err != nil {
		code := contract.ErrSourceUnreachable
		if errors.Is(err, errSecret) {
			code = contract.ErrSecretMissing
		}
		return conn, code, err
	}
	return conn, "", nil
}

// loadDump streams a dump into a target that is signed in to, and returns
// the bytes it wrote. PostgreSQL: the meta's extensions first, then one
// transaction with the dump's SETs made local to it (see
// db.SessionLocalWriter): nothing leaks into pooled sessions, and a failed
// load leaves the target as it was.
func (r *Runner) loadDump(ctx context.Context, repo *restic.Repo, dump dbDump, conn db.Conn) (int64, string, error) {
	engine := dump.Engine
	if engine == "postgresql" {
		v, err := targetPGVersion(ctx, conn)
		if err == nil && dump.Meta.ServerVersion != "" && majorOf(v) < majorOf(dump.Meta.ServerVersion) {
			r.log().Warn("the target's PostgreSQL is older than the source's", "target_version", v, "source_version", dump.Meta.ServerVersion)
		}
		for _, e := range dump.Meta.Extensions {
			if _, err := runSQL(ctx, conn, `CREATE EXTENSION IF NOT EXISTS `+quoteIdent(e.Name)); err != nil {
				r.log().Warn("could not create an extension before the restore", "extension", e.Name, "error", err.Error())
			}
		}
	}
	var cmd *exec.Cmd
	if engine == "mysql" {
		cmd = exec.CommandContext(ctx, "mariadb", append(db.MySQLArgs(conn), conn.Database)...)
		cmd.Env = append(restrictedEnv(), db.MySQLEnv(conn)...)
	} else {
		cmd = exec.CommandContext(ctx, "psql", "--no-psqlrc", "-X", "-q", "-v", "ON_ERROR_STOP=1", "--single-transaction")
		cmd.Env = append(restrictedEnv(), db.PGEnv(conn)...)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return 0, contract.ErrInternal, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Stdout = io.Discard
	if err := cmd.Start(); err != nil {
		return 0, contract.ErrInternal, err
	}
	cw := &counter{w: stdin}
	data := dump.Data
	var dumpErr error
	if engine == "mysql" {
		dumpErr = repo.Dump(ctx, data.ID, "/"+restic.LayoutPath(data.Paths[0]), cw, false)
	} else {
		sl := db.NewSessionLocalWriter(cw)
		dumpErr = repo.Dump(ctx, data.ID, "/"+restic.LayoutPath(data.Paths[0]), sl, false)
		if dumpErr == nil {
			dumpErr = sl.Flush()
		}
	}
	stdin.Close()
	waitErr := cmd.Wait()
	if dumpErr != nil {
		return cw.n, classifyDest(dumpErr, contract.ErrInternal), dumpErr
	}
	if waitErr != nil {
		return cw.n, contract.ErrDumpFailed, fmt.Errorf("loading into the target: %w: %s", waitErr, scrub.Default.String(lastLines(stderr.String(), 5)))
	}
	return cw.n, "", nil
}

// quoteIdent quotes a PostgreSQL identifier.
func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// EnvironmentSSLMode is the sslmode of a credentials environment sign-in;
// only BB_DEV_DB_SSLMODE changes it.
var EnvironmentSSLMode = "require"

// environmentConn signs in as the application's own user: DB_USERNAME and
// DB_PASSWORD from the newest revision of the environment's secret
// (target.secret), so the restored data belongs to that user. Serverless SQL
// is found by external_id; a Managed Database by the target's host and port.
func (r *Runner) environmentConn(ctx context.Context, t contract.Target, region, database, engine string) (db.Conn, error) {
	c := db.Conn{Engine: engine, Database: database, SSLMode: EnvironmentSSLMode}
	data, _, err := r.API.AccessSecretRevision(ctx, r.Env.Region, t.Secret, "latest")
	if err != nil {
		return c, fmt.Errorf("%w: reading the environment's secret: %w", errSecret, err)
	}
	registerDotenv(data)
	vars := parseDotenv(data)
	c.User, c.Password = vars["DB_USERNAME"], vars["DB_PASSWORD"]
	if c.User == "" || c.Password == "" {
		return c, fmt.Errorf("%w: the environment's secret has no DB_USERNAME or DB_PASSWORD", errSecret)
	}
	switch t.Kind {
	case contract.TargetServerlessDatabase:
		c.Host, c.Port = r.serverlessHost(ctx, region, t.ExternalID), 5432
	default:
		if t.Host == "" || t.Port == 0 {
			return c, errors.New("a Managed Database target with credentials environment needs host and port")
		}
		c.Host, c.Port = t.Host, t.Port
	}
	return c, nil
}

func nameOf(s restic.Snapshot) string { return s.Name() }

func restrictedEnv() []string {
	var out []string
	for _, k := range []string{"PATH", "HOME", "LANG", "TZ", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if v, ok := os.LookupEnv(k); ok {
			out = append(out, k+"="+v)
		}
	}
	return out
}

func runSQL(ctx context.Context, c db.Conn, q string) (string, error) {
	cmd := exec.CommandContext(ctx, "psql", "--no-psqlrc", "-X", "-At", "-v", "ON_ERROR_STOP=1", "-c", q)
	cmd.Env = append(restrictedEnv(), db.PGEnv(c)...)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, scrub.Default.String(strings.TrimSpace(e.String())))
	}
	return strings.TrimSpace(o.String()), nil
}

func targetPGVersion(ctx context.Context, c db.Conn) (string, error) {
	return runSQL(ctx, c, "show server_version")
}

func majorOf(v string) int {
	n := 0
	for _, ch := range v {
		if ch < '0' || ch > '9' {
			break
		}
		n = n*10 + int(ch-'0')
	}
	return n
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

type counter struct {
	w io.Writer
	n int64
}

func (c *counter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// restoreBucket streams the objects of the point to the target bucket, one
// PUT (or multipart upload) per object with the metadata from the manifest.
// Nothing is written to local disk.
func (r *Runner) restoreBucket(ctx context.Context, repo *restic.Repo, snaps []restic.Snapshot, rq *contract.RestoreRequest, out contract.RestoreFinished) contract.RestoreFinished {
	t := rq.Target
	region := t.Region
	if region == "" {
		if it, ok := r.Plan.Item(rq.Item); ok {
			region = it.Region
		}
	}
	dst := r.SourceS3(region)
	objects, n, code, err := StreamBucketRestore(ctx, repo, snaps, dst, t.Name, t.Prefix, rq.Paths, false)
	out.Objects, out.Bytes = objects, n
	if err != nil {
		out.Error = cerr(code, err)
		r.log().Error("restore failed", "error", out.Error.Message)
		return out
	}
	out.Status = contract.StatusSuccessful
	r.log().Info("bucket restored", "target", t.Name, "objects", out.Objects, "bytes", out.Bytes)
	return out
}

// restoreKeyFunc returns the function that places a restored key under the
// target prefix. The joined key is cleaned and must stay under the prefix:
// a restore never writes outside it (contract "Requests from the control
// plane"). A prefix with "." or ".." segments is refused outright.
func restoreKeyFunc(targetPrefix string) (func(string) (string, error), error) {
	if err := contract.CheckObjectPath("prefix", targetPrefix); err != nil {
		return nil, err
	}
	base := strings.Trim(targetPrefix, "/")
	return func(key string) (string, error) {
		joined := path.Clean("/" + base + "/" + key)
		if joined == "/"+base || joined == "/" || (base != "" && !strings.HasPrefix(joined, "/"+base+"/")) {
			return "", fmt.Errorf("%w: restored key %q falls outside the prefix", contract.ErrUnsafePath, key)
		}
		return strings.TrimPrefix(joined, "/"), nil
	}, nil
}

// StreamBucketRestore writes the objects of a bucket's snapshots (one, or
// the shards of a sharded bucket) to dst, with the manifest's metadata.
// paths limits it to keys or prefixes. It returns objects, bytes, and on
// failure a contract error code.
func StreamBucketRestore(ctx context.Context, repo *restic.Repo, snaps []restic.Snapshot, dst *s3.Client, targetBucket, targetPrefix string, paths []string, bunny bool) (int64, int64, string, error) {
	var objects, total int64
	name := ""
	for _, s := range snaps {
		if n := nameOf(s); n != "" {
			name = n
			break
		}
	}
	// The manifest is in the unsharded snapshot or the root shard.
	manifest := map[string]bucket.Line{}
	for _, s := range snaps {
		sh, sharded := s.Tag("shard")
		if sharded && sh != bucket.RootShard {
			continue
		}
		var buf bytes.Buffer
		if err := repo.Dump(ctx, s.ID, "/manifest/"+name+".jsonl", &buf, false); err == nil {
			if m, err := bucket.ReadManifest(&buf); err == nil {
				manifest = m
			}
		}
	}
	targetKey, err := restoreKeyFunc(targetPrefix)
	if err != nil {
		return 0, 0, contract.ErrPlan, err
	}
	want := func(key string) bool {
		if len(paths) == 0 {
			return true
		}
		for _, p := range paths {
			p = strings.TrimPrefix(p, "/")
			if key == p || (strings.HasSuffix(p, "/") && strings.HasPrefix(key, p)) || strings.HasPrefix(key, p+"/") {
				return true
			}
		}
		return false
	}
	for _, s := range snaps {
		pr, pw := io.Pipe()
		errc := make(chan error, 1)
		go func(id string) {
			err := repo.Dump(ctx, id, "/buckets/"+name, pw, true)
			pw.CloseWithError(err)
			errc <- err
		}(s.ID)
		tr := tar.NewReader(bufio.NewReaderSize(pr, 1<<20))
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				_ = pr.CloseWithError(err)
				<-errc //nolint:errcheck // the copy error above is the one reported
				return objects, total, classifyDest(err, contract.ErrInternal), fmt.Errorf("reading the snapshot: %w", err)
			}
			if h.Typeflag != tar.TypeReg {
				continue
			}
			key := strings.TrimPrefix(path.Clean("/"+h.Name), "/")
			key = strings.TrimPrefix(key, "buckets/"+name+"/")
			if !want(key) {
				continue
			}
			opts := &s3.PutOptions{}
			if l, ok := manifest[key]; ok {
				opts.Headers = l.PutHeaders(bunny)
			}
			dstKey, err := targetKey(key)
			if err != nil {
				_ = pr.CloseWithError(err)
				<-errc //nolint:errcheck // the refusal above is the one reported
				return objects, total, contract.ErrPlan, err
			}
			n, err := dst.Upload(ctx, targetBucket, dstKey, tr, h.Size, opts)
			if err != nil {
				_ = pr.CloseWithError(err)
				<-errc //nolint:errcheck // the copy error above is the one reported
				code := contract.ErrDestinationUnreachable
				if s3.IsDenied(err) {
					code = contract.ErrDestinationDenied
				}
				return objects, total, code, fmt.Errorf("writing to the target bucket: %w", err)
			}
			objects++
			total += n
		}
		if err := <-errc; err != nil {
			return objects, total, classifyDest(err, contract.ErrInternal), err
		}
	}
	return objects, total, "", nil
}

// ---- dump (download) ----

func (r *Runner) dump(ctx context.Context, req *contract.Request) contract.RestoreFinished {
	dq := req.Dump
	out := contract.RestoreFinished{Request: req.ID, Status: contract.StatusFailed, Target: map[string]string{"kind": "download", "bucket": dq.Upload.Bucket}}
	fail := func(code string, err error) contract.RestoreFinished {
		out.Error = cerr(code, err)
		r.log().Error("dump failed", "error", out.Error.Message)
		return out
	}
	_, repo, err := r.repoFor(ctx, dq.Destination, dq.Repository)
	if err != nil {
		code := contract.ErrPlan
		if errors.Is(err, errForeignKey) {
			code = contract.ErrSecretMissing
		} else if repo == nil && dq.Repository == nil && r.hasDestination(dq.Destination) {
			code = contract.ErrConfig
		}
		return fail(code, err)
	}
	snaps, err := r.pointSnapshots(ctx, repo, dq.Point, dq.Item)
	if err != nil {
		return fail(classifyDest(err, contract.ErrPlan), err)
	}
	if snaps, err = ofDatabase(snaps, dq.Database); err != nil {
		return fail(contract.ErrPlan, err)
	}
	p := "/" + strings.TrimPrefix(dq.Path, "/")
	var snap *restic.Snapshot
	for i := range snaps {
		for _, sp := range snaps[i].Paths {
			if strings.HasPrefix(p, "/"+restic.LayoutPath(sp)) {
				snap = &snaps[i]
			}
		}
	}
	if snap == nil {
		snap = &snaps[0]
	}
	region := dq.Upload.Region
	if region == "" {
		region = r.Env.StateRegion
	}
	dst := r.SourceS3(region)
	pr, pw := io.Pipe()
	errc := make(chan error, 1)
	compress := strings.HasSuffix(dq.Upload.Key, ".zst")
	go func() {
		var w io.WriteCloser = pw
		var zw *zstd.Encoder
		if compress {
			zw, _ = zstd.NewWriter(pw, zstd.WithEncoderLevel(zstd.SpeedDefault))
			w = zw
		}
		err := repo.Dump(ctx, snap.ID, p, w, false)
		if zw != nil {
			if cerr := zw.Close(); err == nil {
				err = cerr
			}
		}
		pw.CloseWithError(err)
		errc <- err
	}()
	ct := "application/octet-stream"
	if compress {
		ct = "application/zstd"
	}
	n, err := dst.Upload(ctx, dq.Upload.Bucket, dq.Upload.Key, pr, -1, &s3.PutOptions{ContentType: ct,
		Headers: map[string][]string{"Content-Disposition": {`attachment; filename="` + path.Base(dq.Upload.Key) + `"`}}})
	derr := <-errc
	if derr != nil {
		return fail(classifyDest(derr, contract.ErrInternal), derr)
	}
	if err != nil {
		return fail(contract.ErrDestinationUnreachable, fmt.Errorf("uploading the download: %w", err))
	}
	out.Bytes, out.Objects, out.Status = n, 1, contract.StatusSuccessful
	out.Download = &contract.Download{Bucket: dq.Upload.Bucket, Key: dq.Upload.Key, ExpiresAt: dq.Upload.ExpiresAt}
	return out
}

// ---- destination test ----

func (r *Runner) testDestination(ctx context.Context, id string) contract.DestinationTested {
	out := contract.DestinationTested{Destination: id}
	d, ok := r.Plan.Destination(id)
	if !ok {
		out.Error = &contract.Error{Code: contract.ErrPlan, Message: "destination is not in the plan"}
		return out
	}
	c, err := r.DestS3(d)
	if err != nil {
		out.Error = cerr(contract.ErrConfig, err)
		return out
	}
	caps, err := Probe(ctx, c, d, r.RunID)
	out.Capabilities = caps
	out.OK = err == nil
	if err != nil {
		code := contract.ErrDestinationUnreachable
		if s3.IsDenied(err) {
			code = contract.ErrDestinationDenied
		}
		out.Error = cerr(code, err)
	}
	return out
}

// ProbePrefix is where the capability test writes and deletes, under the
// repository's prefix: besides locks/, the one place the runner may
// delete (contract "Identities").
const ProbePrefix = ".brewless-test/"

// Probe runs the capability test: PUT, GET, LIST, DELETE on a test prefix,
// versioning, Object Lock and its mode, and a multipart upload.
func Probe(ctx context.Context, c *s3.Client, d contract.Destination, runID string) (contract.Capabilities, error) {
	var caps contract.Capabilities
	base := strings.Trim(d.Prefix, "/")
	if base != "" {
		base += "/"
	}
	key := base + ProbePrefix + runID
	data := []byte("brewless-backup capability test " + runID)
	if _, err := c.Put(ctx, d.Bucket, key, data, nil); err != nil {
		return caps, fmt.Errorf("PUT: %w", err)
	}
	caps.Put = true
	got, _, err := c.GetBytes(ctx, d.Bucket, key)
	if err != nil || !bytes.Equal(got, data) {
		if err == nil {
			err = errors.New("read back different bytes")
		}
		return caps, fmt.Errorf("GET: %w", err)
	}
	caps.Get = true
	found := false
	if err := c.List(ctx, d.Bucket, base+ProbePrefix, func(it s3.ListItem) error {
		if it.Key == key {
			found = true
		}
		return nil
	}); err != nil || !found {
		if err == nil {
			err = errors.New("the test object is not listed")
		}
		return caps, fmt.Errorf("LIST: %w", err)
	}
	caps.List = true
	if err := c.Delete(ctx, d.Bucket, key); err != nil {
		return caps, fmt.Errorf("DELETE: %w", err)
	}
	caps.Delete = true
	if v, err := c.Versioning(ctx, d.Bucket); err == nil {
		caps.Versioning = v == "Enabled"
	}
	if on, mode, _, err := c.ObjectLock(ctx, d.Bucket); err == nil && on {
		caps.ObjectLock = true
		if mode != "" {
			caps.LockMode = &mode
		}
	}
	if d.Kind == "bunny" {
		// Bunny Storage is never immutable, whatever it answers.
		caps.ObjectLock, caps.LockMode = false, nil
	}
	if err := c.MultipartProbe(ctx, d.Bucket, key+".multipart"); err == nil {
		caps.Multipart = true
		_ = c.Delete(ctx, d.Bucket, key+".multipart")
	}
	return caps, nil
}

// ---- keys ----

// recoveryKey adds a recovery key to every destination's repository and
// hands it over encrypted. On a failure nothing is handed over: the keys
// already added stay, because the runner may not delete key files
// (contract "Identities"). Their password lived only in this process and
// was never shown, so they open nothing; the run's log names them, and a
// remove-key request (maintain --request) takes them away.
func (r *Runner) recoveryKey(ctx context.Context, req *contract.Request) (string, *contract.Error) {
	pub := req.RecoveryKey.PublicKey
	algorithm, err := keys.Normalize(req.RecoveryKey.Algorithm)
	if err != nil {
		return contract.StatusFailed, cerr(contract.ErrPlan, err)
	}
	if err := keys.Check(algorithm, pub); err != nil {
		return contract.StatusFailed, cerr(contract.ErrPlan, err)
	}
	password := newRecoveryPassword()
	added := map[string]string{}
	undo := func() {
		for _, id := range sortedKeys(added) {
			r.log().Warn("recovery key not handed over; its key file stays until a remove-key request", "destination", id, "key", added[id])
		}
	}
	for _, d := range r.Plan.Destinations {
		r.SetItem("recovery key " + d.ID)
		repo, err := r.Repo(d, r.Env.RepositoryPassword)
		if err != nil {
			undo()
			return contract.StatusFailed, cerr(contract.ErrConfig, err)
		}
		if ok, err := r.preflight(ctx, d); err != nil || !ok {
			undo()
			if err == nil {
				err = fmt.Errorf("destination %s has no repository yet", d.ID)
			}
			return contract.StatusFailed, cerr(classifyDest(err, contract.ErrDestinationUnreachable), err)
		}
		kid, err := repo.KeyAdd(ctx, password)
		if err != nil {
			undo()
			return contract.StatusFailed, cerr(classifyDest(err, contract.ErrInternal), fmt.Errorf("destination %s: %w", d.ID, err))
		}
		added[d.ID] = kid
	}
	ct, err := keys.Encrypt(algorithm, pub, password)
	if err != nil {
		undo()
		return contract.StatusFailed, cerr(contract.ErrInternal, err)
	}
	data := contract.KeyHandover{Request: req.ID, Ciphertext: ct, Algorithm: algorithm, KeyIDs: added}
	// The ciphertext waits in handover/ until the control plane has it.
	if err := r.Store.PutHandover(ctx, req.ID, map[string]any{"version": 1, "request": req.ID, "ciphertext": ct, "algorithm": algorithm, "key_ids": added, "written_at": r.now()}); err != nil {
		r.log().Warn("could not write the handover file", "error", err.Error())
	}
	rep := r.report(contract.EventKeyHandover, data)
	if err := r.Hook.Send(ctx, marshal(rep)); err != nil {
		r.log().Warn("key.handover not delivered; the control plane reads handover/ instead", "error", scrub.Default.String(err.Error()))
	}
	return contract.StatusSuccessful, nil
}

var newRecoveryPassword = func() string {
	p := idsRecovery()
	scrub.Default.Add(p)
	return p
}

func (r *Runner) removeKey(ctx context.Context, req *contract.Request) contract.KeyRemoved {
	out := contract.KeyRemoved{Request: req.ID, KeyIDs: map[string]string{}}
	var errs []string
	for _, destID := range sortedKeys(req.RemoveKey.KeyIDs) {
		kid := req.RemoveKey.KeyIDs[destID]
		d, ok := r.Plan.Destination(destID)
		if !ok {
			errs = append(errs, destID+": not in the plan")
			continue
		}
		repo, err := r.Repo(d, r.Env.RepositoryPassword)
		if err != nil {
			errs = append(errs, destID+": "+err.Error())
			continue
		}
		if ok, err := r.preflight(ctx, d); err != nil || !ok {
			errs = append(errs, destID+": unreachable or no repository")
			continue
		}
		cur, err := repo.CurrentKey(ctx)
		if err != nil {
			errs = append(errs, destID+": "+err.Error())
			continue
		}
		if strings.HasPrefix(cur, kid) || strings.HasPrefix(kid, cur) {
			errs = append(errs, destID+": refusing to remove the runner's own key")
			continue
		}
		if err := repo.KeyRemove(ctx, kid); err != nil {
			errs = append(errs, destID+": "+err.Error())
			continue
		}
		out.KeyIDs[destID] = kid
	}
	if len(errs) > 0 {
		out.Error = &contract.Error{Code: contract.ErrInternal, Message: scrub.Default.String(strings.Join(errs, "; "))}
	}
	return out
}

// rotateKey replaces the runner key (contract "Keys"): a new password is
// added as a key file to every destination's repository, then stored as a
// new version of the runner key secret. The old key files stay: removing
// them deletes repository files, which only the prune identity may, so the
// control plane follows up with a remove-key request for ReplacedKeyIDs.
// Until then both passwords open every repository, so a job that mounted
// the old version before the rotation keeps working.
//
// The secret is written only after every destination has the new key, so
// a run that breaks off never leaves a secret that opens nothing. On a
// failure before that, the key files already added are reported in KeyIDs:
// their password lived only in this process, and a remove-key request
// takes them away.
func (r *Runner) rotateKey(ctx context.Context, req *contract.Request) contract.KeyRotated {
	out := contract.KeyRotated{Request: req.ID, KeyIDs: map[string]string{}, ReplacedKeyIDs: map[string]string{}}
	fail := func(code string, err error) contract.KeyRotated {
		for _, id := range sortedKeys(out.KeyIDs) {
			r.log().Warn("new runner key not stored; its key file stays until a remove-key request", "destination", id, "key", out.KeyIDs[id])
		}
		out.ReplacedKeyIDs = map[string]string{}
		out.Error = cerr(code, err)
		return out
	}
	if r.Env.RepositoryPassword == "" {
		return fail(contract.ErrSecretMissing, errors.New("there is no runner key to rotate yet; the first backup makes it"))
	}
	secretID, err := r.runnerKeySecretID()
	if err != nil {
		return fail(contract.ErrSecretMissing, err)
	}
	// Another rotation since this job mounted the key: rotating again from
	// the older key would leave the newer one behind.
	latest, err := r.API.AccessSecret(ctx, r.Env.Region, secretID, "latest")
	if err != nil {
		return fail(rotateSecretCode(err), fmt.Errorf("reading the runner key: %w", err))
	}
	if strings.TrimSpace(string(latest)) != r.Env.RepositoryPassword {
		return fail(contract.ErrStale, errors.New("the runner key secret has a newer version than this job mounted; nothing was changed"))
	}

	password := ids.RunnerKey()
	scrub.Default.Add(password)
	for _, d := range r.Plan.Destinations {
		r.SetItem("rotate key " + d.ID)
		repo, err := r.Repo(d, r.Env.RepositoryPassword)
		if err != nil {
			return fail(contract.ErrConfig, err)
		}
		if ok, err := r.preflight(ctx, d); err != nil || !ok {
			if err == nil {
				err = fmt.Errorf("destination %s has no repository yet", d.ID)
			}
			return fail(classifyDest(err, contract.ErrDestinationUnreachable), err)
		}
		old, err := repo.CurrentKey(ctx)
		if err != nil {
			return fail(classifyDest(err, contract.ErrInternal), fmt.Errorf("destination %s: %w", d.ID, err))
		}
		kid, err := repo.KeyAdd(ctx, password)
		if err != nil {
			return fail(classifyDest(err, contract.ErrInternal), fmt.Errorf("destination %s: %w", d.ID, err))
		}
		out.KeyIDs[d.ID] = kid
		out.ReplacedKeyIDs[d.ID] = old
	}

	r.SetItem("rotate key: secret")
	rev, err := r.API.CreateSecretVersion(ctx, r.Env.Region, secretID, []byte(password))
	if err != nil {
		// The answer may be lost after Scaleway stored the version: then the
		// new key is the runner key, and its key files must stay.
		data, rev2, rerr := r.API.AccessSecretRevision(ctx, r.Env.Region, secretID, "latest")
		if rerr != nil || strings.TrimSpace(string(data)) != password {
			return fail(rotateSecretCode(err), fmt.Errorf("storing the new runner key: %w", err))
		}
		rev = rev2
	}
	out.Revision = &rev
	r.Env.RepositoryPassword = password
	r.log().Info("runner key rotated; the old key files wait for a remove-key request", "secret", r.RunnerKeySecret(), "revision", rev, "destinations", len(out.KeyIDs))
	return out
}

// ---- selftest ----

// SelfTest checks the tools and the environment the runner needs.
func SelfTest(ctx context.Context, workDir string) []string {
	var problems []string
	tools := Tools(ctx)
	if v := tools["restic"]; !atLeast(v, 0, 20) {
		problems = append(problems, "restic "+v+" is older than 0.20")
	}
	if v := tools["rclone"]; !atLeast(v, 1, 76) {
		problems = append(problems, "rclone "+v+" is older than 1.76")
	}
	for _, t := range []string{"pg_dump", "pg_restore", "mariadb-dump"} {
		if tools[t] == "" {
			problems = append(problems, t+" is missing")
		}
	}
	for _, t := range []string{"psql", "mariadb"} {
		if _, err := exec.LookPath(t); err != nil {
			problems = append(problems, t+" is missing")
		}
	}
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		problems = append(problems, "work directory: "+err.Error())
	} else if f, err := os.CreateTemp(workDir, "selftest"); err != nil {
		problems = append(problems, "work directory not writable: "+err.Error())
	} else {
		f.Close()
		os.Remove(f.Name())
		// The bucket adapter's mount, as the user the runner runs as.
		if err := rclone.ProbeMount(ctx, workDir); err != nil {
			msg := fmt.Sprintf("FUSE mount as uid %d: %s", os.Getuid(), err)
			if !strings.Contains(msg, "CAP_SYS_ADMIN") {
				msg += " (" + rclone.FUSEContext() + ")"
			}
			problems = append(problems, msg)
		}
	}
	return problems
}

func atLeast(v string, major, minor int) bool {
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 {
		return false
	}
	ma, mi := majorOf(parts[0]), majorOf(parts[1])
	return ma > major || (ma == major && mi >= minor)
}

// RunSelfTest is `run selftest` as a reported run.
func (r *Runner) RunSelfTest(ctx context.Context) int {
	fin := contract.RunFinished{Command: "run", StartedAt: r.Started, Status: contract.StatusSuccessful}
	problems := SelfTest(ctx, r.Env.WorkDir)
	for _, d := range r.Plan.Destinations {
		c, err := r.DestS3(d)
		if err != nil {
			problems = append(problems, d.ID+": "+err.Error())
			continue
		}
		if _, err := c.Versioning(ctx, d.Bucket); err != nil {
			problems = append(problems, d.ID+": "+err.Error())
		}
	}
	if len(problems) > 0 {
		fin.Status = contract.StatusFailed
		fin.Error = &contract.Error{Code: contract.ErrConfig, Message: scrub.Default.String(strings.Join(problems, "; "))}
	}
	return r.Finish(ctx, fin, nil, nil)
}
