package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/brewless/backup/internal/bucket"
	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/db"
	"github.com/brewless/backup/internal/disk"
	"github.com/brewless/backup/internal/kit"
	"github.com/brewless/backup/internal/rclone"
	"github.com/brewless/backup/internal/restic"
	"github.com/brewless/backup/internal/scrub"
	"github.com/brewless/backup/internal/scw"
)

// Tunables, variables so tests can shorten them.
var (
	// NativeMaxAge: an older native backup falls back to a direct dump.
	NativeMaxAge = 26 * time.Hour
	// ExportTimeout is how long the provider may take to prepare a download URL.
	ExportTimeout = 30 * time.Minute
	ExportPoll    = 10 * time.Second
	// DumpFormat is the direct PostgreSQL dump format (provisional, ADR 0020).
	DumpFormat = db.FormatPlain
)

// tags of a snapshot of this run.
func (r *Runner) tags(itemID, kind string, extra ...string) []string {
	t := []string{"bb", "env:" + r.Env.Environment, "run:" + r.pointRun(), "item:" + itemID, "kind:" + kind}
	return append(t, extra...)
}

// dbTags are the tags of a database snapshot; one database of an item with
// databases "all" adds db:<database>, so it keeps a history of its own
// (contract "Inside a repository").
func (r *Runner) dbTags(it contract.Item, part string) []string {
	if it.OneOf != "" {
		return r.tags(it.ID, "database", "part:"+part, "db:"+it.Database)
	}
	return r.tags(it.ID, "database", "part:"+part)
}

type itemOutcome struct {
	result contract.ItemResult
	meta   *kit.DBMeta
	snaps  []string // every snapshot id this item made on the primary
}

func newResult(it contract.Item, started time.Time) contract.ItemResult {
	return contract.ItemResult{ID: it.ID, Kind: it.Kind, Name: it.Name, Status: contract.StatusFailed,
		SnapshotIDs: map[string]string{}, StartedAt: started}
}

// ---- databases ----

func (r *Runner) backupDatabase(ctx context.Context, repo *restic.Repo, primary string, it contract.Item) itemOutcome {
	if it.AllDatabases() {
		return r.backupAllDatabases(ctx, repo, primary, it)
	}
	out := itemOutcome{result: newResult(it, r.now())}
	res := &out.result
	method := it.Method
	var meta *db.Meta
	var sum restic.Summary
	var err error

	if method == "native_export" {
		var fellBack bool
		sum, meta, fellBack, err = r.nativeExport(ctx, repo, it)
		switch {
		case fellBack:
			f := "dump"
			res.Fallback = &f
			method = "dump"
			r.log().Info("no native backup newer than 26 hours; dumping directly", "item", it.Name)
		case err != nil && scw.IsDenied(err):
			// The runner's role may read a database but not export the
			// provider's own backup of it: a read-only role at Scaleway
			// (ServerlessSQLDatabaseReadOnly) is refused the export. The
			// dump reads the same data with what the role does allow.
			f := "dump"
			res.Fallback = &f
			method = "dump"
			r.log().Warn("the native export was refused; dumping directly", "item", it.Name, "error", scrub.Default.String(err.Error()))
			err = nil
		}
	}
	if method == "dump" {
		sum, meta, err = r.directDump(ctx, repo, it)
	}
	if err != nil {
		res.Error = r.dbError(it, method, err)
		res.FinishedAt = r.now()
		return out
	}
	res.SnapshotIDs[primary] = sum.SnapshotID
	res.BytesRead = sum.TotalBytesProcessed
	res.BytesAdded = sum.Added()
	res.Files = 1
	out.snaps = append(out.snaps, sum.SnapshotID)
	if meta.Bytes == 0 {
		meta.Bytes = sum.TotalBytesProcessed
	}

	msum, merr := repo.BackupReader(ctx, "db/"+it.Name+".meta.json", r.dbTags(it, "meta"), bytes.NewReader(meta.JSON()))
	if merr != nil {
		res.Error = cerr(classifyDest(merr, contract.ErrInternal), fmt.Errorf("meta snapshot: %w", merr))
		res.FinishedAt = r.now()
		return out
	}
	out.snaps = append(out.snaps, msum.SnapshotID)
	res.BytesAdded += msum.Added()
	res.Files = 2
	res.Status = contract.StatusSuccessful
	res.FinishedAt = r.now()
	out.meta = &kit.DBMeta{ServerVersion: meta.ServerVersion, Extensions: meta.Extensions, Encoding: meta.Encoding, Bytes: meta.Bytes}
	return out
}

// backupAllDatabases backs up every logical database of a Managed Database
// instance (databases "all", BL-398), each as a database of its own under
// db/<item>/<database>, and reports each. A database that fails does not
// stop the others; the item is successful only when every one is.
func (r *Runner) backupAllDatabases(ctx context.Context, repo *restic.Repo, primary string, it contract.Item) itemOutcome {
	out := itemOutcome{result: newResult(it, r.now())}
	res := &out.result
	names, err := r.API.ManagedDatabases(ctx, it.Region, it.ExternalID)
	if err != nil {
		res.Error = r.dbError(it, "native_export", fmt.Errorf("listing the instance's databases: %w", err))
		res.FinishedAt = r.now()
		return out
	}
	names = BackupDatabaseNames(names, it.ExcludeDatabases)
	if len(names) == 0 {
		res.Error = cerr(contract.ErrPlan, errors.New("the instance has no database to back up"))
		res.FinishedAt = r.now()
		return out
	}
	res.Databases = []contract.DatabaseResult{}
	var failed []string
	var firstErr *contract.Error
	for _, name := range names {
		if r.PastDeadline() {
			e := &contract.Error{Code: contract.ErrDeadline, Message: "the run's deadline passed before this database started"}
			res.Databases = append(res.Databases, contract.DatabaseResult{Name: name, Status: contract.StatusFailed, SnapshotIDs: map[string]string{}, Error: e})
			failed = append(failed, name)
			if firstErr == nil {
				firstErr = e
			}
			continue
		}
		one := it
		one.Databases, one.ExcludeDatabases = "", nil
		one.Database, one.Name, one.OneOf = name, it.Name+"/"+name, it.ID
		r.SetItem(one.Name)
		o := r.backupDatabase(ctx, repo, primary, one)
		d := contract.DatabaseResult{Name: name, Status: o.result.Status, SnapshotIDs: o.result.SnapshotIDs,
			BytesRead: o.result.BytesRead, BytesAdded: o.result.BytesAdded, Fallback: o.result.Fallback, Error: o.result.Error}
		res.Databases = append(res.Databases, d)
		out.snaps = append(out.snaps, o.snaps...)
		res.BytesRead += o.result.BytesRead
		res.BytesAdded += o.result.BytesAdded
		res.Files += o.result.Files
		if d.Status != contract.StatusSuccessful {
			failed = append(failed, name)
			if firstErr == nil {
				firstErr = d.Error
			}
			continue
		}
		// The item's own snapshot and kit entry: the main database, or else the first that succeeded.
		if _, ok := res.SnapshotIDs[primary]; !ok || name == it.Database {
			res.SnapshotIDs[primary] = o.result.SnapshotIDs[primary]
			out.meta = o.meta
		}
	}
	res.FinishedAt = r.now()
	if len(failed) == 0 {
		res.Status = contract.StatusSuccessful
		return out
	}
	code := contract.ErrDumpFailed
	if firstErr != nil {
		code = firstErr.Code
	}
	res.Error = &contract.Error{Code: code, Message: scrub.Default.String(fmt.Sprintf("%d of %d databases failed: %s", len(failed), len(names), strings.Join(failed, ", ")))}
	return out
}

// BackupDatabaseNames are the databases of an instance that databases "all"
// backs up: every name but the system databases and the ones left out, in
// order and once.
func BackupDatabaseNames(names, exclude []string) []string {
	skip := map[string]bool{}
	for _, n := range contract.SystemDatabases {
		skip[n] = true
	}
	for _, n := range exclude {
		skip[n] = true
	}
	var out []string
	for _, n := range names {
		if n == "" || skip[n] {
			continue
		}
		skip[n] = true
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (r *Runner) dbError(it contract.Item, method string, err error) *contract.Error {
	switch {
	case errors.Is(err, errSecret):
		return cerr(contract.ErrSecretMissing, err)
	case scw.IsDenied(err):
		return cerr(contract.ErrSourceDenied, err)
	case errors.Is(err, errExportTimeout):
		return cerr(contract.ErrExportTimeout, err)
	case errors.Is(err, errUnreachable):
		return cerr(contract.ErrSourceUnreachable, err)
	case destinationSide(err) && !strings.Contains(strings.ToLower(err.Error()), "pg_dump") && !strings.Contains(strings.ToLower(err.Error()), "mariadb-dump"):
		return cerr(classifyDest(err, contract.ErrInternal), err)
	case method == "native_export":
		return cerr(contract.ErrExportFailed, err)
	default:
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "password authentication failed") || strings.Contains(msg, "access denied for user") || strings.Contains(msg, "permission denied") {
			return cerr(contract.ErrSourceDenied, err)
		}
		if strings.Contains(msg, "could not connect") || strings.Contains(msg, "connection refused") || strings.Contains(msg, "can't connect") || strings.Contains(msg, "timeout expired") || strings.Contains(msg, "could not translate host") {
			return cerr(contract.ErrSourceUnreachable, err)
		}
		return cerr(contract.ErrDumpFailed, err)
	}
}

var (
	errSecret        = errors.New("credentials not mounted")
	errExportTimeout = errors.New("export timed out")
	errUnreachable   = errors.New("source unreachable")
)

// nativeExport takes the newest native backup. It returns fellBack when
// there is none newer than NativeMaxAge.
func (r *Runner) nativeExport(ctx context.Context, repo *restic.Repo, it contract.Item) (restic.Summary, *db.Meta, bool, error) {
	var backups []scw.Backup
	var err error
	serverless := it.Kind == contract.KindServerlessDatabase
	if serverless {
		backups, err = r.API.ServerlessBackups(ctx, it.Region, it.ExternalID)
	} else {
		backups, err = r.API.ManagedBackups(ctx, it.Region, it.ExternalID)
	}
	if err != nil {
		return restic.Summary{}, nil, false, fmt.Errorf("listing native backups: %w", err)
	}
	newest, url := pickNativeBackup(backups, serverless, it.Database, r.Now())
	if newest == nil {
		return restic.Summary{}, nil, true, nil
	}
	if url == "" {
		url, err = r.exportURL(ctx, serverless, it.Region, newest.ID)
		if err != nil {
			return restic.Summary{}, nil, false, err
		}
	}
	scrub.Default.Add(url)

	tmp := filepath.Join(r.Env.WorkDir, "tmp")
	_ = os.MkdirAll(tmp, 0o700)
	tocPath := filepath.Join(tmp, it.ID+".toc")
	bytesPath := filepath.Join(tmp, it.ID+".bytes")
	defer os.Remove(tocPath)
	defer os.Remove(bytesPath)
	env := []string{db.ExportURLEnv + "=" + url, db.ExportTOCEnv + "=" + tocPath, db.ExportBytesEnv + "=" + bytesPath}
	sum, err := repo.BackupCommand(ctx, "db/"+it.Name+".sql", r.dbTags(it, "data"), env, r.selfExe, "internal-export")
	if err != nil {
		return sum, nil, false, err
	}
	toc, _ := os.ReadFile(tocPath)
	meta := db.MetaFromTOC(string(toc))
	if it.Engine == "mysql" {
		meta.Engine = "mysql"
		meta.Warnings = []string{"native export: no catalogue information in the archive"}
	}
	bid, bat := newest.ID, newest.CreatedAt
	meta.Source = db.Source{Method: "native_export", BackupID: &bid, BackupAt: &bat}
	if b, err := os.ReadFile(bytesPath); err == nil {
		meta.Bytes, _ = strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	}
	if v, err := db.ToolVersion(ctx, "pg_restore"); err == nil && it.Engine == "postgresql" {
		meta.Tool = "pg_restore " + v
	}
	return sum, meta, false, nil
}

// LinkMargin: a download link that ends sooner than this is prepared again.
const LinkMargin = 10 * time.Minute

// pickNativeBackup chooses the native backup to export: the newest ready one
// no older than NativeMaxAge, but one whose download link is prepared already
// over a newer one without. Brewless prepares that link before a run of a
// Managed Database (BL-543), because Scaleway refuses the export itself to
// the runner's read-only role; the link is then all the runner needs.
func pickNativeBackup(backups []scw.Backup, serverless bool, database string, now time.Time) (*scw.Backup, string) {
	var newest, linked *scw.Backup
	for i := range backups {
		b := &backups[i]
		if b.Status != "ready" || now.Sub(b.CreatedAt) > NativeMaxAge {
			continue
		}
		if !serverless && b.DatabaseName != "" && b.DatabaseName != database {
			continue
		}
		if newest == nil || b.CreatedAt.After(newest.CreatedAt) {
			newest = b
		}
		if b.DownloadURL != nil && *b.DownloadURL != "" && b.DownloadURLExpiresAt != nil && b.DownloadURLExpiresAt.After(now.Add(LinkMargin)) &&
			(linked == nil || b.CreatedAt.After(linked.CreatedAt)) {
			linked = b
		}
	}
	if linked != nil {
		return linked, *linked.DownloadURL
	}
	return newest, ""
}

func (r *Runner) exportURL(ctx context.Context, serverless bool, region, backupID string) (string, error) {
	var b *scw.Backup
	var err error
	if serverless {
		b, err = r.API.ServerlessExport(ctx, region, backupID)
	} else {
		b, err = r.API.ManagedExport(ctx, region, backupID)
	}
	if err != nil {
		return "", fmt.Errorf("export of backup %s: %w", backupID, err)
	}
	deadline := r.Now().Add(ExportTimeout)
	for b.DownloadURL == nil || *b.DownloadURL == "" {
		if r.Now().After(deadline) {
			return "", fmt.Errorf("%w: backup %s has no download URL after %s", errExportTimeout, backupID, ExportTimeout)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(ExportPoll):
		}
		if serverless {
			b, err = r.API.ServerlessBackup(ctx, region, backupID)
		} else {
			b, err = r.API.ManagedBackup(ctx, region, backupID)
		}
		if err != nil {
			return "", fmt.Errorf("export of backup %s: %w", backupID, err)
		}
		if b.Status == "error" {
			return "", fmt.Errorf("export of backup %s failed at the provider", backupID)
		}
	}
	return *b.DownloadURL, nil
}

// dbConn finds how to reach a database: through IAM (Serverless SQL) or a
// mounted secret (Managed), by the item's (or a restore target's) id.
// serverlessHost is a Serverless SQL database's host: its endpoint when the
// API gives one, the documented name otherwise.
func (r *Runner) serverlessHost(ctx context.Context, region, externalID string) string {
	host := externalID + ".pg.sdb." + region + ".scw.cloud"
	if d, err := r.API.ServerlessDatabaseGet(ctx, region, externalID); err == nil && d.Endpoint != "" {
		if h := hostFromEndpoint(d.Endpoint); h != "" {
			host = h
		}
	}
	return host
}

// principal is the IAM principal of the job's key: the one the control plane
// gave, or else what IAM says, which needs a right the key's policy may lack.
func (r *Runner) principal(ctx context.Context) (string, error) {
	if r.Env.Principal != "" {
		return r.Env.Principal, nil
	}
	return r.API.Principal(ctx, r.Env.AccessKey)
}

func (r *Runner) dbConn(ctx context.Context, id, kind, region, externalID, credentials, database, engine string) (db.Conn, error) {
	c := db.Conn{Engine: engine, Database: database, SSLMode: "require"}
	switch credentials {
	case "iam":
		user, err := r.principal(ctx)
		if err != nil {
			return c, fmt.Errorf("finding the IAM principal of the runner's key: %w", err)
		}
		c.User, c.Password, c.Port, c.SSLMode = user, r.Env.SecretKey, 5432, EnvironmentSSLMode
		c.Host = r.serverlessHost(ctx, region, externalID)
		return c, nil
	case "secret", "":
		s, err := r.Env.DB(id)
		if err != nil {
			return c, fmt.Errorf("%w: %w", errSecret, err)
		}
		c.User, c.Password = s.User, s.Password
		if s.SSLMode != "" {
			c.SSLMode = s.SSLMode
		}
		if s.Host != "" {
			c.Host, c.Port = s.Host, s.Port
			return c, nil
		}
		if kind == contract.KindDatabase {
			inst, err := r.API.ManagedInstance(ctx, region, externalID)
			if err != nil {
				return c, fmt.Errorf("reading the Managed Database: %w", err)
			}
			h, p, ok := inst.PublicEndpoint()
			if !ok {
				return c, fmt.Errorf("%w: the Managed Database has no public endpoint (the Instance fallback is not in v1)", errUnreachable)
			}
			c.Host, c.Port = h, p
			return c, nil
		}
		c.Host, c.Port = externalID+".pg.sdb."+region+".scw.cloud", 5432
		return c, nil
	}
	return c, fmt.Errorf("unknown credentials %q", credentials)
}

var endpointHost = regexp.MustCompile(`^(?:[a-z]+://)?(?:[^@/]*@)?([^:/?]+)`)

func hostFromEndpoint(ep string) string {
	m := endpointHost.FindStringSubmatch(ep)
	if len(m) == 2 {
		return m[1]
	}
	return ""
}

func (r *Runner) directDump(ctx context.Context, repo *restic.Repo, it contract.Item) (restic.Summary, *db.Meta, error) {
	conn, err := r.dbConn(ctx, it.ID, it.Kind, it.Region, it.ExternalID, it.Credentials, it.Database, it.Engine)
	if err != nil {
		return restic.Summary{}, nil, err
	}
	tags := r.dbTags(it, "data")
	file := "db/" + it.Name + ".sql"
	switch it.Engine {
	case "postgresql":
		meta, err := db.PGMeta(ctx, conn)
		if err != nil {
			return restic.Summary{}, nil, fmt.Errorf("reading the database's catalogue: %w", err)
		}
		meta.Format = DumpFormat
		if DumpFormat == db.FormatCustomNoZip {
			file = "db/" + it.Name + ".dump"
		}
		sum, err := repo.BackupCommand(ctx, file, tags, db.PGEnv(conn), db.PGDumpCommand(DumpFormat)...)
		return sum, meta, err
	case "mysql":
		meta, err := db.MySQLMeta(ctx, conn)
		if err != nil {
			return restic.Summary{}, nil, fmt.Errorf("reading the database's catalogue: %w", err)
		}
		sum, err := repo.BackupCommand(ctx, file, tags, db.MySQLEnv(conn), db.MariaDBDumpCommand(conn)...)
		return sum, meta, err
	}
	return restic.Summary{}, nil, fmt.Errorf("unknown engine %q", it.Engine)
}

// ---- buckets ----

// BucketSource presents a bucket's objects as files in dir, with
// LastModified as mtime, for restic to read; Close takes them away again.
// The plan item's source picks one (contract "plan.json"): copy, the
// default, copies the bucket to the job's disk, because a Serverless Job
// has no CAP_SYS_ADMIN and cannot mount (pilot, 3 December 2026); mount is
// the read-only rclone mount, for the temporary Instance.
type BucketSource interface {
	Open(ctx context.Context, bucket, dir string, filters []string) (io.Closer, error)
}

// NewBucketSource returns the source a bucket item asks for.
var NewBucketSource = func(r *Runner, it contract.Item) BucketSource {
	if it.Source == contract.SourceMount {
		return mountSource{remote: r.SourceRemote(it.Region)}
	}
	return copySource{remote: r.SourceRemote(it.Region)}
}

type mountSource struct{ remote rclone.Remote }

func (m mountSource) Open(ctx context.Context, bucket, dir string, filters []string) (io.Closer, error) {
	return rclone.MountReadOnly(ctx, m.remote, bucket, dir, filters)
}

type copySource struct{ remote rclone.Remote }

// Open copies the bucket into dir, which it empties first; Close removes it.
func (c copySource) Open(ctx context.Context, bucket, dir string, filters []string) (io.Closer, error) {
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	cl := removeDir(dir)
	if err := rclone.CopyBucket(ctx, c.remote, bucket, dir, filters); err != nil {
		_ = cl.Close()
		return nil, err
	}
	return cl, nil
}

type removeDir string

func (d removeDir) Close() error { return os.RemoveAll(string(d)) }

// copyHeadroom is the free space a copy leaves for restic's cache and the
// manifest.
const copyHeadroom = 512 << 20

// fitsOnDisk refuses a copy that would not fit: above limits.copy_bytes,
// or more than the free space under dir less the headroom. Nothing is
// copied then, not even a part.
func (r *Runner) fitsOnDisk(dir string, size int64) error {
	if max := r.Plan.Limits.CopyBytes; max > 0 && size > max {
		return fmt.Errorf("the bucket holds %s, more than the %s a job copies to its disk (limits.copy_bytes); it needs source mount on the temporary Instance", bucket.FormatSize(size), bucket.FormatSize(max))
	}
	free, err := disk.Free(dir)
	if err != nil {
		return fmt.Errorf("reading the free disk space: %w", err)
	}
	if size+copyHeadroom > free {
		return fmt.Errorf("the bucket holds %s and the job's disk has %s free; it needs source mount on the temporary Instance", bucket.FormatSize(size), bucket.FormatSize(free))
	}
	return nil
}

func (r *Runner) srcDir() string {
	// A stable path: restic finds the parent snapshot by host and paths,
	// so the next run only reads what changed.
	return filepath.Join(r.Env.WorkDir, "src")
}

func (r *Runner) backupBucket(ctx context.Context, repo *restic.Repo, primary string, it contract.Item) itemOutcome {
	out := itemOutcome{result: newResult(it, r.now())}
	res := &out.result
	fail := func(code string, err error) itemOutcome {
		res.Error = cerr(code, err)
		res.FinishedAt = r.now()
		return out
	}
	src := r.SourceS3(it.Region)
	excl := bucket.ParseExclusions(it.Exclude)
	sharded := it.Shard == "prefix"
	// The change feed (changefeed.go): a bucket nothing changed in is carried; in a sharded one only changed shards are read.
	feed := r.feedFor(ctx, repo, it)
	if !sharded && feed.result != nil && !feed.full() && len(feed.changed) == 0 {
		return r.carried(it, primary, feed)
	}
	res.ChangeFeed = feed.result

	// 1. The manifest, incremental against the previous one.
	prev := map[string]bucket.Line{}
	prevTags := []string{"item:" + it.ID, "kind:bucket"}
	if sharded {
		prevTags = append(prevTags, bucket.ShardTag(bucket.RootShard))
	}
	if snaps, err := repo.Snapshots(ctx, prevTags...); err == nil && len(snaps) > 0 {
		last := snaps[len(snaps)-1]
		var buf bytes.Buffer
		if err := repo.Dump(ctx, last.ID, "/manifest/"+it.Name+".jsonl", &buf, false); err == nil {
			if m, err := bucket.ReadManifest(&buf); err == nil {
				prev = m
			}
		}
	}
	dir := r.srcDir()
	if err := os.MkdirAll(filepath.Join(dir, "manifest"), 0o700); err != nil {
		return fail(contract.ErrInternal, err)
	}
	manifestPath := filepath.Join(dir, "manifest", it.Name+".jsonl")
	mf, err := os.Create(manifestPath)
	if err != nil {
		return fail(contract.ErrInternal, err)
	}
	stats, err := bucket.WriteManifest(ctx, src, it.Name, "", excl, prev, mf)
	mf.Close()
	defer os.Remove(manifestPath)
	if err != nil {
		code := contract.ErrSourceUnreachable
		if errors.Is(err, context.DeadlineExceeded) {
			code = contract.ErrDeadline
		} else if isDenied(err) {
			code = contract.ErrSourceDenied
		}
		return fail(code, fmt.Errorf("listing the bucket: %w", err))
	}
	r.log().Info("manifest written", "item", it.Name, "objects", stats.Objects, "heads", stats.Heads, "reused", stats.Reused)

	// 2. The objects as files: copied to the job's disk, or mounted.
	mountDir := filepath.Join(dir, "buckets", it.Name)
	verb := "copying"
	if it.Source == contract.SourceMount {
		verb = "mounting"
	} else if err := r.fitsOnDisk(dir, stats.Bytes); err != nil {
		return fail(contract.ErrSourceTooLarge, err)
	}
	mnt, err := NewBucketSource(r, it).Open(ctx, it.Name, mountDir, excl.RcloneFilters())
	if err != nil {
		code := contract.ErrSourceUnreachable
		if isDenied(err) {
			code = contract.ErrSourceDenied
		}
		return fail(code, fmt.Errorf("%s the bucket: %w", verb, err))
	}
	defer mnt.Close()

	rel := filepath.Join("buckets", it.Name)
	manifestRel := filepath.Join("manifest", it.Name+".jsonl")
	add := func(sum restic.Summary) {
		out.snaps = append(out.snaps, sum.SnapshotID)
		res.BytesRead += sum.TotalBytesProcessed
		res.BytesAdded += sum.Added()
		res.Files += sum.TotalFilesProcessed
	}
	if !sharded {
		sum, err := repo.BackupPaths(ctx, dir, []string{rel, manifestRel}, r.tags(it.ID, "bucket"), nil)
		if err != nil {
			return fail(bucketErr(err), err)
		}
		add(sum)
		res.SnapshotIDs[primary] = sum.SnapshotID
		res.Files-- // the manifest is not an object
	} else {
		prefixes, err := src.Prefixes(ctx, it.Name, "")
		if err != nil {
			return fail(contract.ErrSourceUnreachable, fmt.Errorf("listing prefixes: %w", err))
		}
		shards := bucket.Shards(prefixes, excl)
		var carryTags []string
		for _, sh := range shards {
			if !feed.read(sh) {
				carryTags = append(carryTags, carryTagOf(sh))
			}
		}
		if feed.result != nil {
			feed.result.ShardsCarried = len(carryTags)
		}
		for _, sh := range shards {
			if !feed.read(sh) {
				continue
			}
			if r.PastDeadline() {
				return fail(contract.ErrDeadline, errors.New("deadline reached between shards"))
			}
			r.SetItem(it.Name + " (" + sh + ")")
			var paths, excludes []string
			if sh == bucket.RootShard {
				paths = []string{rel, manifestRel}
				for _, p := range prefixes {
					excludes = append(excludes, escapeGlob(filepath.Join(dir, rel, strings.TrimSuffix(p, "/"))))
				}
			} else {
				paths = []string{filepath.Join(rel, strings.TrimSuffix(sh, "/"))}
			}
			tags := r.tags(it.ID, "bucket", bucket.ShardTag(sh))
			if sh == bucket.RootShard {
				tags = append(tags, carryTags...)
			}
			sum, err := repo.BackupPaths(ctx, dir, paths, tags, excludes)
			if err != nil {
				return fail(bucketErr(err), fmt.Errorf("shard %s: %w", sh, err))
			}
			add(sum)
			if sh == bucket.RootShard {
				res.SnapshotIDs[primary] = sum.SnapshotID
				res.Files--
			}
		}
	}
	res.Status = contract.StatusSuccessful
	res.FinishedAt = r.now()
	return out
}

func isDenied(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "403") || strings.Contains(msg, "accessdenied")
}

func bucketErr(err error) string {
	if restic.IsExit(err, restic.ExitIncomplete) {
		return contract.ErrSourceUnreachable
	}
	return classifyDest(err, contract.ErrInternal)
}

func escapeGlob(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)
	return r.Replace(s)
}

// ---- configuration ----

func (r *Runner) configDir() string {
	if fi, err := os.Stat("/dev/shm"); err == nil && fi.IsDir() {
		return "/dev/shm/brewless-backup-config"
	}
	return filepath.Join(os.TempDir(), "brewless-backup-config")
}

func (r *Runner) backupConfig(ctx context.Context, repo *restic.Repo, primary string, envRaw []byte, snap *contract.EnvSnapshot) itemOutcome {
	it := contract.Item{ID: r.Env.Environment, Kind: contract.KindConfig, Name: "configuration"}
	out := itemOutcome{result: newResult(it, r.now())}
	res := &out.result
	fail := func(code string, err error) itemOutcome {
		res.Error = cerr(code, err)
		res.FinishedAt = r.now()
		return out
	}
	if envRaw == nil {
		return fail(contract.ErrPlan, errors.New("no env-snapshot.json in the state bucket"))
	}
	// The dotenv lives only in memory-backed storage (/dev/shm) for the
	// seconds restic needs, and is removed afterwards.
	base := r.configDir()
	dir := filepath.Join(base, "config")
	_ = os.RemoveAll(base)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fail(contract.ErrInternal, err)
	}
	defer os.RemoveAll(base)
	if err := os.WriteFile(filepath.Join(dir, "env-snapshot.json"), envRaw, 0o600); err != nil {
		return fail(contract.ErrInternal, err)
	}
	if r.Plan.Secrets && snap != nil && snap.Secret != nil && snap.Secret.ID != "" {
		data, err := r.API.AccessSecret(ctx, r.Env.Region, snap.Secret.ID, strconv.Itoa(snap.Secret.Revision))
		if err != nil {
			code := contract.ErrSecretMissing
			if scw.IsDenied(err) {
				code = contract.ErrSourceDenied
			}
			return fail(code, fmt.Errorf("reading revision %d of the environment's secret: %w", snap.Secret.Revision, err))
		}
		registerDotenv(data)
		if err := os.WriteFile(filepath.Join(dir, "env.dotenv"), data, 0o600); err != nil {
			return fail(contract.ErrInternal, err)
		}
	}
	sum, err := repo.BackupPaths(ctx, base, []string{"config"}, r.tags(it.ID, "config"), nil)
	if err != nil {
		return fail(classifyDest(err, contract.ErrInternal), err)
	}
	out.snaps = []string{sum.SnapshotID}
	res.SnapshotIDs[primary] = sum.SnapshotID
	res.BytesRead, res.BytesAdded, res.Files = sum.TotalBytesProcessed, sum.Added(), sum.TotalFilesProcessed
	res.Status = contract.StatusSuccessful
	res.FinishedAt = r.now()
	return out
}

// registerDotenv adds every value of a dotenv to the scrubber.
func registerDotenv(data []byte) {
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		_, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		scrub.Default.Add(v)
	}
}
