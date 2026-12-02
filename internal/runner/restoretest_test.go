package runner

import (
	"context"
	"crypto/md5" //nolint:gosec // test of the ETag comparison
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"hash/crc32"
	"hash/crc64"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/brewless/backup/internal/bucket"
	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/contract/schematest"
	"github.com/brewless/backup/internal/restic"
)

func str(s string) *string { return &s }

func lines(sizes ...int64) []bucket.Line {
	var out []bucket.Line
	for i, s := range sizes {
		out = append(out, bucket.Line{Key: "k" + string(rune('a'+i)), Size: s})
	}
	return out
}

func TestSampleLines(t *testing.T) {
	ls := lines(10, 20, 3000, 40, 50, 60)
	got := SampleLines(ls, 3, 100, rand.New(rand.NewPCG(1, 2)))
	if len(got) != 3 {
		t.Fatalf("%d lines", len(got))
	}
	for _, l := range got {
		if l.Size > 100 {
			t.Fatalf("an object over the limit: %d", l.Size)
		}
	}
	// The same seed picks the same, whatever order the manifest map gave.
	rev := append([]bucket.Line{}, ls...)
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	again := SampleLines(rev, 3, 100, rand.New(rand.NewPCG(1, 2)))
	for i := range got {
		if got[i].Key != again[i].Key {
			t.Fatal("a seeded sample is not stable")
		}
	}
	if n := len(SampleLines(ls, 50, 0, rand.New(rand.NewPCG(1, 2)))); n != 6 {
		t.Fatalf("no limit and a larger sample: %d", n)
	}
	if n := len(SampleLines(ls, 5, 1, rand.New(rand.NewPCG(1, 2)))); n != 0 {
		t.Fatalf("everything over the limit: %d", n)
	}
}

func TestObjectCheck(t *testing.T) {
	data := []byte("hello restore test")
	sha := sha256.Sum256(data)
	md := md5.Sum(data) //nolint:gosec // test
	crc := crc32.New(crc32.MakeTable(crc32.Castagnoli))
	crc.Write(data)
	cases := []struct {
		name   string
		line   bucket.Line
		method string
		ok     bool
	}{
		{"sha256", bucket.Line{Size: int64(len(data)), ChecksumAlgorithm: str("SHA256"), Checksum: str(base64.StdEncoding.EncodeToString(sha[:]))}, MethodChecksum, true},
		{"crc32c", bucket.Line{Size: int64(len(data)), ChecksumAlgorithm: str("CRC32C"), Checksum: str(base64.StdEncoding.EncodeToString(crc.Sum(nil)))}, MethodChecksum, true},
		{"wrong checksum", bucket.Line{Size: int64(len(data)), ChecksumAlgorithm: str("SHA256"), Checksum: str(base64.StdEncoding.EncodeToString(make([]byte, 32)))}, MethodChecksum, false},
		{"etag", bucket.Line{Size: int64(len(data)), ETag: hex.EncodeToString(md[:])}, MethodETagMD5, true},
		{"quoted upper etag", bucket.Line{Size: int64(len(data)), ETag: `"` + strings.ToUpper(hex.EncodeToString(md[:])) + `"`}, MethodETagMD5, true},
		{"wrong etag", bucket.Line{Size: int64(len(data)), ETag: strings.Repeat("0", 32)}, MethodETagMD5, false},
		{"multipart etag", bucket.Line{Size: int64(len(data)), ETag: hex.EncodeToString(md[:]) + "-3"}, MethodSizeOnly, true},
		{"composite checksum, multipart etag", bucket.Line{Size: int64(len(data)), ChecksumAlgorithm: str("CRC32"), Checksum: str("AAAAAA==-3"), ETag: "abc-3"}, MethodSizeOnly, true},
		{"unknown algorithm falls back to the etag", bucket.Line{Size: int64(len(data)), ChecksumAlgorithm: str("XXH3"), Checksum: str("x"), ETag: hex.EncodeToString(md[:])}, MethodETagMD5, true},
		{"size differs", bucket.Line{Size: 1}, MethodSizeOnly, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			oc := NewObjectCheck(c.line)
			oc.Write(data[:5])
			oc.Write(data[5:])
			if oc.Method != c.method || oc.Match(c.line) != c.ok {
				t.Fatalf("method %s match %v, want %s %v", oc.Method, oc.Match(c.line), c.method, c.ok)
			}
		})
	}
}

// CRC-64/NVME's check value, as S3 computes it.
func TestCRC64NVME(t *testing.T) {
	if got := crc64.Checksum([]byte("123456789"), crc64NVME); got != 0xae8b14860a799888 {
		t.Fatalf("%x", got)
	}
}

func TestWeakestMethod(t *testing.T) {
	if !weaker(MethodSizeOnly, MethodETagMD5) || !weaker(MethodETagMD5, MethodChecksum) || weaker(MethodChecksum, MethodSizeOnly) {
		t.Fatal("order")
	}
}

func TestWithinTolerance(t *testing.T) {
	for _, c := range []struct {
		est, exact int64
		pct        int
		ok         bool
	}{
		{1000, 1100, 10, true}, {1000, 900, 10, true}, {1000, 1101, 10, false}, {1000, 899, 10, false},
		{1000, 1000, 0, true}, {1000, 1001, 0, false}, {0, 0, 10, true}, {0, 5, 100, false},
	} {
		if WithinTolerance(c.est, c.exact, c.pct) != c.ok {
			t.Errorf("%+v", c)
		}
	}
}

func TestTablesToCheck(t *testing.T) {
	got := TablesToCheck([]string{"migrations", "public.users"}, map[string]int64{"public.users": 5, "app.orders": 10, "public.migrations": 1})
	var names []string
	for _, x := range got {
		names = append(names, x.String())
	}
	if strings.Join(names, ",") != "public.migrations,public.users,app.orders" {
		t.Fatal(names)
	}
	rows := RowTables(map[string]int64{"public.users": 5, "app.orders": 10, "public.big": 5000}, 10, map[string]bool{"app.orders": true})
	if len(rows) != 1 || rows[0].String() != "public.big" {
		t.Fatal(rows)
	}
	if q := (pgTable{"we\"ird", "t"}).Quoted(); q != `"we""ird"."t"` {
		t.Fatal(q)
	}
	if quoteLiteral(`o'k`) != `'o''k'` {
		t.Fatal("literal")
	}
}

func TestStatuses(t *testing.T) {
	c := func(s string) contract.CheckResult { return contract.CheckResult{Status: s} }
	if ItemStatus([]contract.CheckResult{c("passed"), c("skipped")}) != "passed" ||
		ItemStatus([]contract.CheckResult{c("passed"), c("failed")}) != "failed" ||
		ItemStatus([]contract.CheckResult{c("skipped")}) != "skipped" {
		t.Fatal("item")
	}
	it := func(s string) contract.RestoreTestResult { return contract.RestoreTestResult{Status: s} }
	for _, x := range []struct {
		items []contract.RestoreTestResult
		want  string
	}{
		{[]contract.RestoreTestResult{it("passed"), it("skipped")}, "successful"},
		{[]contract.RestoreTestResult{it("skipped")}, "successful"},
		{[]contract.RestoreTestResult{it("passed"), it("failed")}, "partial"},
		{[]contract.RestoreTestResult{it("failed"), it("skipped")}, "failed"},
		{nil, "successful"},
	} {
		if got := RestoreTestStatus(x.items); got != x.want {
			t.Errorf("%v: %s, want %s", x.items, got, x.want)
		}
	}
}

func TestSnapshotFor(t *testing.T) {
	snaps := []restic.Snapshot{
		{ID: "root", Tags: []string{"kind:bucket", bucket.ShardTag(bucket.RootShard)}},
		{ID: "photos", Tags: []string{"kind:bucket", bucket.ShardTag("photos/")}},
		{ID: "comma", Tags: []string{"kind:bucket", bucket.ShardTag("a,b/")}},
	}
	for key, want := range map[string]string{"photos/x.jpg": "photos", "top.txt": "root", "a,b/c": "comma", "photosx/y": "root"} {
		if got := snapshotFor(snaps, key); got == nil || got.ID != want {
			t.Errorf("%s: %v", key, got)
		}
	}
	if got := snapshotFor([]restic.Snapshot{{ID: "one", Tags: []string{"kind:bucket"}}}, "a/b"); got == nil || got.ID != "one" {
		t.Fatal("unsharded")
	}
}

// A restore test whose destination is not in the plan fails as a whole,
// and its report still matches the schema.
func TestRestoreTestReportMatchesTheSchema(t *testing.T) {
	f := newFixture(t)
	r := f.runner(t, "run")
	b, _ := schematest.ReadExample("request-restore-test.json")
	req, err := contract.ParseRequest(b, "01m4zwek75be66z5a1xnm9v2e1", contract.RequestRestoreTest)
	if err != nil {
		t.Fatal(err)
	}
	req.RestoreTest.Destination = "01m9zzz0000000000000000000"
	rep := r.restoreTest(context.Background(), req)
	if rep.Status != contract.StatusFailed || rep.Error == nil || rep.Error.Code != contract.ErrPlan || len(rep.Items) != 0 {
		t.Fatalf("%+v", rep)
	}
	if err := schematest.Validate("report", marshal(r.report(contract.EventRestoreTested, rep))); err != nil {
		t.Fatal(err)
	}
	// A full report of every kind of item and check.
	n := func(v int64) *int64 { return &v }
	full := contract.RestoreTested{Request: req.ID, Status: contract.StatusPartial, Point: "run:x", Destination: "01m9zzz0000000000000000000", Items: []contract.RestoreTestResult{
		{ID: "01m50050fz9g3ap6az4zajqk2m", Kind: "serverless_database", Name: "db", Status: "failed", Checks: []contract.CheckResult{
			{Name: "restore", Status: "passed"}, {Name: "tables", Status: "failed", Expected: n(3), Actual: n(2), Tables: []string{"public.x"}, Reason: reasonMissing},
			{Name: "rows", Status: "skipped", Expected: n(0), Actual: n(0), Reason: reasonBelowMinimum}, skipped("extensions", reasonNoMeta)},
			Bytes: 10, Objects: 1, Error: &contract.Error{Code: contract.ErrCheckFailed, Message: "x"}},
		{ID: "01m50050fz9g3ap6az4zajqk2n", Kind: "bucket", Name: "b", Status: "passed", Checks: []contract.CheckResult{{Name: "sample", Status: "passed", Expected: n(2), Actual: n(2), Reason: MethodSizeOnly}}},
		{ID: "01m50050fz9g3ap6az4zajqk2p", Kind: "database", Name: "m", Status: "skipped", Checks: []contract.CheckResult{skipped("restore", reasonNotSupported)}},
	}}
	if err := schematest.Validate("report", marshal(r.report(contract.EventRestoreTested, full))); err != nil {
		t.Fatalf("%v\n%s", err, marshal(r.report(contract.EventRestoreTested, full)))
	}
}
