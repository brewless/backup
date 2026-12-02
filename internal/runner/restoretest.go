package runner

import (
	"bytes"
	"context"
	"crypto/md5"  //nolint:gosec // S3 ETags are MD5; this compares, it protects nothing
	"crypto/sha1" //nolint:gosec // an S3 checksum algorithm; this compares, it protects nothing
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"math/rand/v2"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/brewless/backup/internal/bucket"
	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/db"
	"github.com/brewless/backup/internal/restic"
)

// Restore tests (contract "Restore tests", BL-402). The runner loads every
// database of the recovery point into the temporary Serverless SQL Database
// the control plane made for it, signed in as the restore identity, and
// checks what arrived; it reads a sample of every bucket back from the
// repository and compares it with the manifest. Nothing is written to disk,
// and nothing is ever dropped or deleted: the control plane removes the
// temporary databases. Reports and logs hold counts and table names only,
// never an object key or a row.

// Methods of a sample check, from strongest to weakest.
const (
	MethodChecksum = "checksum"
	MethodETagMD5  = "etag_md5"
	MethodSizeOnly = "size_only"
)

// Reasons of a skipped check.
const (
	reasonNotSupported  = "not_supported_yet"
	reasonNoMeta        = "no_meta"
	reasonRestoreFailed = "restore_failed"
	reasonBelowMinimum  = "below_minimum"
	reasonNoObjects     = "no_objects"
	reasonNoManifest    = "no_manifest"
	reasonMissing       = "missing"
)

// maxCheckTables is how many table names one check names at most.
const maxCheckTables = 10

// sampleRand picks the objects of a sample; tests replace it.
var sampleRand = func() *rand.Rand { return rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())) } //nolint:gosec // picks which objects to compare; it protects nothing

func (r *Runner) restoreTest(ctx context.Context, req *contract.Request) contract.RestoreTested {
	rt := req.RestoreTest
	out := contract.RestoreTested{Request: req.ID, Status: contract.StatusFailed, Point: rt.Point, Destination: rt.Destination, Items: []contract.RestoreTestResult{}}
	fail := func(code string, err error) contract.RestoreTested {
		out.Error = cerr(code, err)
		r.log().Error("restore test failed", "error", out.Error.Message)
		return out
	}
	d, ok := r.Plan.Destination(rt.Destination)
	if !ok {
		return fail(contract.ErrPlan, fmt.Errorf("destination %s is not in the plan", rt.Destination))
	}
	repo, err := r.Repo(d, r.Env.RepositoryPassword)
	if err != nil {
		return fail(contract.ErrConfig, err)
	}
	for _, t := range rt.Databases {
		out.Items = append(out.Items, r.testDatabase(ctx, repo, rt.Point, t))
	}
	for _, b := range rt.Buckets {
		out.Items = append(out.Items, r.testBucket(ctx, repo, rt.Point, b))
	}
	out.Status = RestoreTestStatus(out.Items)
	failed := 0
	for _, it := range out.Items {
		if it.Status == contract.CheckFailed {
			failed++
		}
	}
	if failed > 0 {
		out.Error = &contract.Error{Code: contract.ErrCheckFailed, Message: fmt.Sprintf("%d of %d items failed the restore test", failed, len(out.Items))}
	}
	r.log().Info("restore test finished", "status", out.Status, "items", len(out.Items), "failed", failed)
	return out
}

// RestoreTestStatus is the test's status from its items: successful when
// none failed (skipped ones do not count), partial when some failed and
// some passed, failed otherwise.
func RestoreTestStatus(items []contract.RestoreTestResult) string {
	passed, failed := 0, 0
	for _, it := range items {
		switch it.Status {
		case contract.CheckPassed:
			passed++
		case contract.CheckFailed:
			failed++
		}
	}
	switch {
	case failed == 0:
		return contract.StatusSuccessful
	case passed > 0:
		return contract.StatusPartial
	}
	return contract.StatusFailed
}

// ItemStatus is an item's status from its checks: failed when one failed,
// skipped when every check was skipped, passed otherwise.
func ItemStatus(checks []contract.CheckResult) string {
	skipped := 0
	for _, c := range checks {
		if c.Status == contract.CheckFailed {
			return contract.CheckFailed
		}
		if c.Status == contract.CheckSkipped {
			skipped++
		}
	}
	if skipped == len(checks) {
		return contract.CheckSkipped
	}
	return contract.CheckPassed
}

// WithinTolerance reports whether an exact count lies within percent of
// the estimate.
func WithinTolerance(estimate, exact int64, percent int) bool {
	diff := exact - estimate
	if diff < 0 {
		diff = -diff
	}
	return diff*100 <= int64(percent)*estimate
}

func count(n int) *int64 {
	v := int64(n)
	return &v
}

func skipped(name, reason string) contract.CheckResult {
	return contract.CheckResult{Name: name, Status: contract.CheckSkipped, Reason: reason}
}

func firstTables(names []string) []string {
	sort.Strings(names)
	if len(names) > maxCheckTables {
		names = names[:maxCheckTables]
	}
	return names
}

// ---- databases ----

func (r *Runner) testDatabase(ctx context.Context, repo *restic.Repo, point string, t contract.RestoreTestDatabase) contract.RestoreTestResult {
	started := r.Now()
	res := contract.RestoreTestResult{ID: t.Item, Kind: contract.KindServerlessDatabase, Name: t.Target.Name, Checks: []contract.CheckResult{}}
	item, ok := r.Plan.Item(t.Item)
	done := func() contract.RestoreTestResult {
		res.Status = ItemStatus(res.Checks)
		res.Seconds = int64(r.Now().Sub(started).Seconds())
		return res
	}
	failRestore := func(code string, err error) contract.RestoreTestResult {
		res.Error = cerr(code, err)
		res.Checks = append(res.Checks, contract.CheckResult{Name: contract.CheckRestore, Status: contract.CheckFailed})
		for _, n := range []string{contract.CheckTables, contract.CheckRows, contract.CheckExtensions} {
			res.Checks = append(res.Checks, skipped(n, reasonRestoreFailed))
		}
		r.log().Error("restore test: loading a database failed", "item", item.Name, "error", res.Error.Message)
		return done()
	}
	if !ok {
		return failRestore(contract.ErrPlan, fmt.Errorf("item %s is not in the plan", t.Item))
	}
	res.Kind, res.Name = item.Kind, item.Name
	if !item.IsDatabase() {
		return failRestore(contract.ErrPlan, fmt.Errorf("item %s is not a database", item.Name))
	}
	notSupported := func() contract.RestoreTestResult {
		res.Checks = append(res.Checks, skipped(contract.CheckRestore, reasonNotSupported))
		r.log().Info("restore test: MySQL is not tested yet", "item", item.Name)
		return done()
	}
	if item.Engine == "mysql" {
		return notSupported()
	}
	r.SetItem("restore test " + item.Name)
	snaps, err := r.pointSnapshots(ctx, repo, point, t.Item)
	if err != nil {
		return failRestore(classifyDest(err, contract.ErrPlan), err)
	}
	dump, err := r.readDump(ctx, repo, snaps, item)
	if err != nil {
		return failRestore(contract.ErrPlan, err)
	}
	if dump.Engine == "mysql" {
		return notSupported()
	}
	conn, code, err := r.targetConn(ctx, t.Target, item, dump.Engine)
	if err != nil {
		return failRestore(code, err)
	}
	n, code, err := r.loadDump(ctx, repo, dump, conn)
	res.Bytes, res.Objects = n, 1
	if err != nil {
		return failRestore(code, err)
	}
	res.Checks = append(res.Checks, contract.CheckResult{Name: contract.CheckRestore, Status: contract.CheckPassed})

	tables, missing, err := r.checkTables(ctx, conn, t.ExpectTables, dump)
	res.Checks = append(res.Checks, tables)
	if err != nil {
		res.Error = cerr(contract.ErrCheckFailed, err)
	}
	rows, err := r.checkRows(ctx, conn, t, dump, missing)
	res.Checks = append(res.Checks, rows)
	if err != nil && res.Error == nil {
		res.Error = cerr(contract.ErrCheckFailed, err)
	}
	ext, err := checkExtensions(ctx, conn, dump)
	res.Checks = append(res.Checks, ext)
	if err != nil && res.Error == nil {
		res.Error = cerr(contract.ErrCheckFailed, err)
	}
	out := done()
	if out.Status == contract.CheckFailed && out.Error == nil {
		out.Error = &contract.Error{Code: contract.ErrCheckFailed, Message: "the restored database did not pass every check"}
	}
	r.log().Info("restore test: database checked", "item", item.Name, "status", out.Status, "bytes", n)
	return out
}

// pgTable is a table as `schema.table`; a name without a schema is in public.
type pgTable struct{ Schema, Name string }

func parseTable(s string) pgTable {
	if sch, name, ok := strings.Cut(s, "."); ok {
		return pgTable{sch, name}
	}
	return pgTable{"public", s}
}

func (t pgTable) String() string { return t.Schema + "." + t.Name }

func (t pgTable) Quoted() string { return quoteIdent(t.Schema) + "." + quoteIdent(t.Name) }

func quoteLiteral(s string) string { return `'` + strings.ReplaceAll(s, `'`, `''`) + `'` }

// TablesToCheck is every expected table and every table of the meta, once, in order.
func TablesToCheck(expect []string, meta map[string]int64) []pgTable {
	seen := map[string]bool{}
	var out []pgTable
	add := func(s string) {
		t := parseTable(s)
		if !seen[t.String()] {
			seen[t.String()] = true
			out = append(out, t)
		}
	}
	for _, e := range expect {
		add(e)
	}
	keys := make([]string, 0, len(meta))
	for k := range meta {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		add(k)
	}
	return out
}

// sqlBatch is how many tables one query asks about.
const sqlBatch = 100

// checkTables asks the target which of the tables are missing.
func (r *Runner) checkTables(ctx context.Context, conn db.Conn, expect []string, dump dbDump) (contract.CheckResult, map[string]bool, error) {
	missing := map[string]bool{}
	if !dump.HasMeta && len(expect) == 0 {
		return skipped(contract.CheckTables, reasonNoMeta), missing, nil
	}
	tables := TablesToCheck(expect, dump.Meta.Rows)
	for i := 0; i < len(tables); i += sqlBatch {
		batch := tables[i:min(i+sqlBatch, len(tables))]
		vals := make([]string, len(batch))
		for j, t := range batch {
			vals[j] = fmt.Sprintf("(%d, to_regclass(%s))", j, quoteLiteral(t.Quoted()))
		}
		outStr, err := runSQL(ctx, conn, "select n from (values "+strings.Join(vals, ", ")+") v(n, r) where r is null order by n")
		if err != nil {
			return contract.CheckResult{Name: contract.CheckTables, Status: contract.CheckFailed, Expected: count(len(tables))}, missing, fmt.Errorf("looking up the tables: %w", err)
		}
		for _, line := range strings.Fields(outStr) {
			j, err := strconv.Atoi(line)
			if err == nil && j >= 0 && j < len(batch) {
				missing[batch[j].String()] = true
			}
		}
	}
	c := contract.CheckResult{Name: contract.CheckTables, Status: contract.CheckPassed, Expected: count(len(tables)), Actual: count(len(tables) - len(missing))}
	if len(missing) > 0 {
		c.Status, c.Reason = contract.CheckFailed, reasonMissing
		names := make([]string, 0, len(missing))
		for k := range missing {
			names = append(names, k)
		}
		c.Tables = firstTables(names)
	}
	return c, missing, nil
}

// RowTables are the tables of the meta whose estimate is at least the
// minimum and that exist in the target.
func RowTables(meta map[string]int64, minimum int64, missing map[string]bool) []pgTable {
	var out []pgTable
	for _, t := range TablesToCheck(nil, meta) {
		if meta[t.String()] >= minimum && !missing[t.String()] {
			out = append(out, t)
		}
	}
	return out
}

// checkRows compares exact row counts with the meta's estimates.
func (r *Runner) checkRows(ctx context.Context, conn db.Conn, t contract.RestoreTestDatabase, dump dbDump, missing map[string]bool) (contract.CheckResult, error) {
	if !dump.HasMeta {
		return skipped(contract.CheckRows, reasonNoMeta), nil
	}
	tables := RowTables(dump.Meta.Rows, t.RowMinimum, missing)
	if len(tables) == 0 {
		c := skipped(contract.CheckRows, reasonBelowMinimum)
		c.Expected, c.Actual = count(0), count(0)
		return c, nil
	}
	var off []string
	for i := 0; i < len(tables); i += sqlBatch {
		batch := tables[i:min(i+sqlBatch, len(tables))]
		parts := make([]string, len(batch))
		for j, tb := range batch {
			parts[j] = "(select count(*) from " + tb.Quoted() + ")"
		}
		outStr, err := runSQL(ctx, conn, "select "+strings.Join(parts, ", "))
		fields := strings.Split(outStr, "|")
		if err != nil || len(fields) != len(batch) {
			if err == nil {
				err = errors.New("unexpected answer")
			}
			return contract.CheckResult{Name: contract.CheckRows, Status: contract.CheckFailed, Expected: count(len(tables))}, fmt.Errorf("counting rows: %w", err)
		}
		for j, f := range fields {
			exact, err := strconv.ParseInt(strings.TrimSpace(f), 10, 64)
			if err != nil || !WithinTolerance(dump.Meta.Rows[batch[j].String()], exact, t.RowTolerancePercent) {
				off = append(off, batch[j].String())
			}
		}
	}
	c := contract.CheckResult{Name: contract.CheckRows, Status: contract.CheckPassed, Expected: count(len(tables)), Actual: count(len(tables) - len(off))}
	if len(off) > 0 {
		c.Status, c.Tables = contract.CheckFailed, firstTables(off)
	}
	return c, nil
}

// checkExtensions looks for every extension of the meta in pg_extension.
func checkExtensions(ctx context.Context, conn db.Conn, dump dbDump) (contract.CheckResult, error) {
	if !dump.HasMeta {
		return skipped(contract.CheckExtensions, reasonNoMeta), nil
	}
	want := len(dump.Meta.Extensions)
	if want == 0 {
		return contract.CheckResult{Name: contract.CheckExtensions, Status: contract.CheckPassed, Expected: count(0), Actual: count(0)}, nil
	}
	outStr, err := runSQL(ctx, conn, "select extname from pg_extension")
	if err != nil {
		return contract.CheckResult{Name: contract.CheckExtensions, Status: contract.CheckFailed, Expected: count(want)}, fmt.Errorf("listing the extensions: %w", err)
	}
	have := map[string]bool{}
	for _, l := range strings.Split(outStr, "\n") {
		have[strings.TrimSpace(l)] = true
	}
	found := 0
	for _, e := range dump.Meta.Extensions {
		if have[e.Name] {
			found++
		}
	}
	c := contract.CheckResult{Name: contract.CheckExtensions, Status: contract.CheckPassed, Expected: count(want), Actual: count(found)}
	if found < want {
		c.Status, c.Reason = contract.CheckFailed, reasonMissing
	}
	return c, nil
}

// ---- buckets ----

func (r *Runner) testBucket(ctx context.Context, repo *restic.Repo, point string, b contract.RestoreTestBucket) contract.RestoreTestResult {
	started := r.Now()
	res := contract.RestoreTestResult{ID: b.Item, Kind: contract.KindBucket, Checks: []contract.CheckResult{}}
	done := func() contract.RestoreTestResult {
		res.Status = ItemStatus(res.Checks)
		res.Seconds = int64(r.Now().Sub(started).Seconds())
		if res.Status == contract.CheckFailed && res.Error == nil {
			res.Error = &contract.Error{Code: contract.ErrCheckFailed, Message: "objects read back differ from the manifest"}
		}
		return res
	}
	fail := func(code string, err error, reason string) contract.RestoreTestResult {
		res.Error = cerr(code, err)
		res.Checks = append(res.Checks, contract.CheckResult{Name: contract.CheckSample, Status: contract.CheckFailed, Expected: count(b.Sample), Actual: count(0), Reason: reason})
		r.log().Error("restore test: reading a bucket back failed", "item", res.Name, "error", res.Error.Message)
		return done()
	}
	item, ok := r.Plan.Item(b.Item)
	if !ok || item.Kind != contract.KindBucket {
		return fail(contract.ErrPlan, fmt.Errorf("item %s is not a bucket of the plan", b.Item), "")
	}
	res.Name = item.Name
	r.SetItem("restore test " + item.Name)
	snaps, err := r.pointSnapshots(ctx, repo, point, b.Item)
	if err != nil {
		return fail(classifyDest(err, contract.ErrPlan), err, "")
	}
	name := item.Name
	for _, s := range snaps {
		if n := nameOf(s); n != "" {
			name = n
			break
		}
	}
	var manifest map[string]bucket.Line
	for _, s := range snaps {
		if sh, sharded := s.Tag("shard"); sharded && sh != bucket.RootShard {
			continue
		}
		var buf bytes.Buffer
		if err := repo.Dump(ctx, s.ID, "/manifest/"+name+".jsonl", &buf, false); err == nil {
			if m, err := bucket.ReadManifest(&buf); err == nil {
				manifest = m
			}
		}
	}
	if manifest == nil {
		return fail(contract.ErrCheckFailed, errors.New("the recovery point holds no manifest of this bucket"), reasonNoManifest)
	}
	lines := make([]bucket.Line, 0, len(manifest))
	for _, l := range manifest {
		lines = append(lines, l)
	}
	sample := SampleLines(lines, b.Sample, b.MaxObjectBytes, sampleRand())
	if len(sample) == 0 {
		c := skipped(contract.CheckSample, reasonNoObjects)
		c.Expected, c.Actual = count(0), count(0)
		res.Checks = append(res.Checks, c)
		return done()
	}
	matched, readErrors := 0, 0
	weakest := MethodChecksum
	for _, l := range sample {
		oc := NewObjectCheck(l)
		snap := snapshotFor(snaps, l.Key)
		if snap == nil {
			readErrors++
			continue
		}
		// The object key never reaches a log or a report: restic's error may name it.
		if err := repo.Dump(ctx, snap.ID, "/buckets/"+name+"/"+l.Key, oc, false); err != nil {
			readErrors++
			res.Bytes += oc.Size
			continue
		}
		res.Bytes += oc.Size
		if weaker(oc.Method, weakest) {
			weakest = oc.Method
		}
		if oc.Match(l) {
			matched++
		}
	}
	res.Objects = int64(len(sample))
	c := contract.CheckResult{Name: contract.CheckSample, Status: contract.CheckPassed, Expected: count(len(sample)), Actual: count(matched), Reason: weakest}
	if matched < len(sample) {
		c.Status = contract.CheckFailed
		msg := fmt.Sprintf("%d of %d objects read back differ from the manifest", len(sample)-matched-readErrors, len(sample))
		if readErrors > 0 {
			msg += fmt.Sprintf("; %d could not be read from the repository", readErrors)
		}
		res.Error = &contract.Error{Code: contract.ErrCheckFailed, Message: msg}
	}
	res.Checks = append(res.Checks, c)
	r.log().Info("restore test: bucket sampled", "item", item.Name, "objects", len(sample), "matched", matched, "method", weakest)
	return done()
}

// SampleLines picks up to n lines at random among those no larger than
// maxBytes (0: any size), in a stable order before picking so a seeded
// rand picks the same.
func SampleLines(lines []bucket.Line, n int, maxBytes int64, rnd *rand.Rand) []bucket.Line {
	var pool []bucket.Line
	for _, l := range lines {
		if maxBytes > 0 && l.Size > maxBytes {
			continue
		}
		pool = append(pool, l)
	}
	sort.Slice(pool, func(i, j int) bool { return pool[i].Key < pool[j].Key })
	rnd.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
	if len(pool) > n {
		pool = pool[:n]
	}
	return pool
}

// snapshotFor is the snapshot that holds a key: the shard of its top-level
// prefix, else the root shard or the unsharded snapshot.
func snapshotFor(snaps []restic.Snapshot, key string) *restic.Snapshot {
	var root *restic.Snapshot
	for i := range snaps {
		sh, sharded := snaps[i].Tag("shard")
		if !sharded || sh == bucket.RootShard {
			if root == nil {
				root = &snaps[i]
			}
			continue
		}
		if p := strings.ReplaceAll(sh, "%2C", ","); strings.HasPrefix(key, p) {
			return &snaps[i]
		}
	}
	return root
}

var md5Hex = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ObjectCheck hashes an object as it streams past and compares it with its
// manifest line.
type ObjectCheck struct {
	Method string
	Size   int64
	h      hash.Hash
}

// NewObjectCheck chooses how a line can be checked: its own checksum, the
// MD5 of a single-part ETag, or only its size.
func NewObjectCheck(l bucket.Line) *ObjectCheck {
	c := &ObjectCheck{Method: MethodSizeOnly}
	if l.ChecksumAlgorithm != nil && l.Checksum != nil && !strings.Contains(*l.Checksum, "-") {
		if h := checksumHash(*l.ChecksumAlgorithm); h != nil {
			c.Method, c.h = MethodChecksum, h
			return c
		}
	}
	if md5Hex.MatchString(strings.ToLower(strings.Trim(l.ETag, `"`))) {
		c.Method, c.h = MethodETagMD5, md5.New() //nolint:gosec // see the import
	}
	return c
}

func checksumHash(alg string) hash.Hash {
	switch strings.ToUpper(alg) {
	case "CRC32":
		return crc32.NewIEEE()
	case "CRC32C":
		return crc32.New(crc32.MakeTable(crc32.Castagnoli))
	case "CRC64NVME":
		return crc64.New(crc64NVME)
	case "SHA1":
		return sha1.New() //nolint:gosec // see the import
	case "SHA256":
		return sha256.New()
	}
	return nil
}

// crc64NVME is CRC-64/NVME, reflected polynomial 0x9a6c9329ac4bc9b5.
var crc64NVME = crc64.MakeTable(0x9a6c9329ac4bc9b5)

func (c *ObjectCheck) Write(p []byte) (int, error) {
	c.Size += int64(len(p))
	if c.h != nil {
		c.h.Write(p)
	}
	return len(p), nil
}

// Match reports whether what streamed past is the object of the line.
func (c *ObjectCheck) Match(l bucket.Line) bool {
	if c.Size != l.Size {
		return false
	}
	switch c.Method {
	case MethodChecksum:
		return base64.StdEncoding.EncodeToString(c.h.Sum(nil)) == *l.Checksum
	case MethodETagMD5:
		return hex.EncodeToString(c.h.Sum(nil)) == strings.ToLower(strings.Trim(l.ETag, `"`))
	}
	return true
}

func weaker(a, b string) bool {
	rank := map[string]int{MethodChecksum: 0, MethodETagMD5: 1, MethodSizeOnly: 2}
	return rank[a] > rank[b]
}
