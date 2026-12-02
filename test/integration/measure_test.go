//go:build integration

package integration

// The measurements phase 0 would have made (ADR 0020, "Open points"),
// run with BB_IT_MEASURE=1 scripts/it.sh -run TestMeasure. Results go to
// test/results/measurements.jsonl for the ADR amendment.

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/s3"
)

func measuring(t *testing.T) {
	if os.Getenv("BB_IT_MEASURE") == "" {
		t.Skip("set BB_IT_MEASURE=1")
	}
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

// peakRSS samples /proc while fn runs and returns the highest VmHWM (KiB)
// seen for processes named name.
func peakRSS(name string, fn func()) int64 {
	var peak atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Millisecond):
			}
			entries, _ := os.ReadDir("/proc")
			for _, e := range entries {
				comm, err := os.ReadFile("/proc/" + e.Name() + "/comm")
				if err != nil || strings.TrimSpace(string(comm)) != name {
					continue
				}
				f, err := os.Open("/proc/" + e.Name() + "/status")
				if err != nil {
					continue
				}
				sc := bufio.NewScanner(f)
				for sc.Scan() {
					if v, ok := strings.CutPrefix(sc.Text(), "VmHWM:"); ok {
						kb, _ := strconv.ParseInt(strings.Fields(v)[0], 10, 64)
						if kb > peak.Load() {
							peak.Store(kb)
						}
					}
				}
				f.Close()
			}
		}
	}()
	fn()
	close(stop)
	wg.Wait()
	return peak.Load()
}

// T6: added data per run at 1% changed rows, plain SQL against custom
// format without compression; and how long each takes to load.
func TestMeasureDumpFormat(t *testing.T) {
	measuring(t)
	servers := pgServers(t)
	pg := servers[len(servers)-1]
	mb := envInt("BB_IT_DB_MB", 200)
	rows := mb * 1024 * 1024 / 300
	src := "measure_" + randHex(3)
	psql(t, pg.host, "postgres", "create database "+src)
	psql(t, pg.host, src, fmt.Sprintf(`create table events (id bigint primary key, account int, kind text, payload text, at timestamptz);
insert into events select i, i %% 5000, 'kind-'||(i %% 17), repeat(md5(i::text), 7), timestamptz '2026-01-01' + i * interval '1 second' from generate_series(1, %d) i;`, rows))
	psql(t, pg.host, src, "vacuum analyze events")
	size := psql(t, pg.host, src, "select pg_database_size(current_database())")
	t.Logf("database: %s bytes, %d rows", size, rows)

	type scenario struct{ format, pattern string }
	for _, sc := range []scenario{{"plain", "spread"}, {"custom-z0", "spread"}, {"plain", "clustered"}, {"custom-z0", "clustered"}} {
		format := sc.format
		e := newEnv(t)
		it := contract.Item{ID: ulid(), Kind: "database", Name: "m", Region: "fr-par", ExternalID: "x", Engine: "postgresql", Method: "dump", Database: src, Credentials: "secret"}
		e.dbSecret(it.ID, map[string]any{"user": "postgres", "password": os.Getenv("BB_IT_PG_PASSWORD"), "host": pg.host, "port": 5432, "sslmode": "disable"})
		e.plan.Items = []contract.Item{it}
		e.plan.Secrets = false
		e.plan.Limits.CheckSubsetPercent = 1
		e.password = "k-" + randHex(16)
		e.vars["BB_REPOSITORY_PASSWORD"] = e.password
		e.vars["BB_DEV_PG_FORMAT"] = format
		e.destination("primary", "", 0)
		e.writePlan()
		e.writeEnvSnapshot("", 1)
		var added []float64
		var durations []float64
		var read float64
		for run := 0; run < 7; run++ {
			if run > 0 {
				// 1% of the rows change, spread over the table.
				if sc.pattern == "spread" {
					psql(t, pg.host, src, fmt.Sprintf(`update events set payload = md5(random()::text) || substr(payload, 33), at = now() where id %% 100 = %d`, run))
				} else {
					// 1% of the rows in one contiguous range, as recent rows usually are.
					from := rows/100*run*7 + 1
					psql(t, pg.host, src, fmt.Sprintf(`update events set payload = md5(random()::text) || substr(payload, 33), at = now() where id between %d and %d`, from, from+rows/100))
				}
			}
			r := e.run("backup")
			if r.code != 0 {
				t.Fatalf("%s run %d exit %d\n%s", format, run, r.code, r.stdout)
			}
			fins := e.hook.find("run.finished")
			item := fins[len(fins)-1]["data"].(map[string]any)["items"].([]any)[0].(map[string]any)
			added = append(added, item["bytes_added"].(float64))
			read = item["bytes_read"].(float64)
			durations = append(durations, r.dur.Seconds())
		}
		// Loading time of the stored format into a fresh database.
		target := "load_" + randHex(3)
		psql(t, pg.host, "postgres", "create database "+target)
		file := "/db/m.sql"
		if format == "custom-z0" {
			file = "/db/m.dump"
		}
		p := e.plan.Destinations[0]
		dump := exec.Command("restic", "-o", "s3.bucket-lookup=path", "--no-cache", "dump", "latest", file, "--tag", "part:data")
		dump.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + e.work, "RESTIC_REPOSITORY=s3:" + p.Endpoint + "/" + p.Bucket + "/" + p.Prefix,
			"RESTIC_PASSWORD=" + e.password, "AWS_ACCESS_KEY_ID=" + os.Getenv("BB_IT_S3_ACCESS"), "AWS_SECRET_ACCESS_KEY=" + os.Getenv("BB_IT_S3_SECRET")}
		var load *exec.Cmd
		if format == "plain" {
			load = exec.Command("psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-h", pg.host, "-U", "postgres", "-d", target)
		} else {
			load = exec.Command("pg_restore", "-h", pg.host, "-U", "postgres", "-d", target, "--no-owner")
		}
		load.Env = append(os.Environ(), "PGPASSWORD="+os.Getenv("BB_IT_PG_PASSWORD"), "PGSSLMODE=disable")
		pipe, _ := dump.StdoutPipe()
		load.Stdin = pipe
		start := time.Now()
		if err := dump.Start(); err != nil {
			t.Fatal(err)
		}
		if out, err := load.CombinedOutput(); err != nil {
			t.Fatalf("load %s: %v %s", format, err, out)
		}
		dump.Wait()
		loadSecs := time.Since(start).Seconds()
		var later float64
		for _, a := range added[1:] {
			later += a
		}
		avg := later / float64(len(added)-1)
		dbBytes, _ := strconv.ParseFloat(size, 64)
		measurement(t, map[string]any{
			"test": "T6", "format": format, "mutation": sc.pattern, "db_bytes": dbBytes, "dump_bytes": read, "rows": rows,
			"first_run_added": added[0], "added_per_run": added[1:], "avg_added_after_first": avg,
			"avg_added_percent_of_db": 100 * avg / dbBytes, "run_seconds": durations, "load_seconds": loadSecs,
		})
	}
}

// T10: one bucket with many small objects: run duration, restic's peak
// memory, and the second (incremental) run with 1% changed.
func TestMeasureManyObjects(t *testing.T) {
	measuring(t)
	n := envInt("BB_IT_OBJECTS", 100000)
	e := newEnv(t)
	src := "many-" + randHex(4)
	bucket(t, src, "", 0)
	c := admin(t)
	ctx := context.Background()
	put := func(keys <-chan int, gen int) {
		var wg sync.WaitGroup
		for w := 0; w < 64; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range keys {
					key := fmt.Sprintf("p%02d/d%03d/obj-%07d.txt", i%50, (i/50)%200, i)
					body := []byte(fmt.Sprintf("object %d generation %d %s", i, gen, strings.Repeat("x", 64)))
					for a := 0; a < 5; a++ {
						if _, err := c.Put(ctx, src, key, body, &s3.PutOptions{ContentType: "text/plain"}); err == nil {
							break
						}
						time.Sleep(time.Second)
					}
				}
			}()
		}
		wg.Wait()
	}
	start := time.Now()
	ch := make(chan int, 1024)
	go func() {
		for i := 0; i < n; i++ {
			ch <- i
		}
		close(ch)
	}()
	put(ch, 0)
	t.Logf("%d objects written in %s", n, time.Since(start))

	e.plan.Items = []contract.Item{{ID: ulid(), Kind: "bucket", Name: src, Region: "fr-par", Exclude: []string{}, Shard: "none"}}
	e.plan.Secrets = false
	e.plan.Limits.CheckSubsetPercent = 1
	// A run of millions of objects outlasts the default hour; past the
	// deadline the configuration item is skipped and the run is partial.
	e.plan.Limits.RunSeconds = 12 * 3600
	e.password = "k-" + randHex(16)
	e.vars["BB_REPOSITORY_PASSWORD"] = e.password
	dirCache := os.Getenv("BB_IT_RCLONE_DIR_CACHE")
	if dirCache != "" {
		e.vars["BB_DEV_RCLONE_DIR_CACHE"] = dirCache
	} else {
		dirCache = "1h"
	}
	e.destination("primary", "", 0)
	e.writePlan()
	e.writeEnvSnapshot("", 1)

	for run := 0; run < 2; run++ {
		if run == 1 {
			ch := make(chan int, 1024)
			go func() {
				for i := 0; i < n; i += 100 {
					ch <- i
				}
				close(ch)
			}()
			put(ch, 1)
		}
		var r result
		var rclonePeak int64
		resticPeak := peakRSS("restic", func() {
			rclonePeak = peakRSS("rclone", func() { r = e.run("backup") })
		})
		fins := e.hook.find("run.finished")
		if r.code != 0 {
			var last any
			if len(fins) > 0 {
				last = fins[len(fins)-1]["data"]
			}
			t.Fatalf("run %d exit %d\nrun.finished: %v\n%s", run, r.code, last, r.stdout[max(0, len(r.stdout)-4000):])
		}
		item := fins[len(fins)-1]["data"].(map[string]any)["items"].([]any)[0].(map[string]any)
		heads := ""
		for _, line := range strings.Split(r.stdout, "\n") {
			if strings.Contains(line, `"manifest written"`) {
				heads = line
			}
		}
		measurement(t, map[string]any{
			"test": "T10", "objects": n, "run": run, "rclone_dir_cache": dirCache, "seconds": r.dur.Seconds(), "restic_peak_rss_mb": resticPeak / 1024,
			"rclone_peak_rss_mb": rclonePeak / 1024, "bytes_added": item["bytes_added"], "files": item["files"], "manifest": heads,
		})
	}
}
