// Package recovertool is the offline recovery tool (`brewless-backup recover`).
// It needs recovery.json (or the repository's location), an access key
// that can read the bucket and the recovery key. It never calls Brewless.
package recovertool

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strings"
	"text/tabwriter"

	"golang.org/x/term"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/db"
	"github.com/brewless/backup/internal/restic"
	"github.com/brewless/backup/internal/runner"
	"github.com/brewless/backup/internal/s3"
	"github.com/brewless/backup/internal/scrub"
	"github.com/brewless/backup/internal/version"
)

const usage = `brewless-backup recover: restore without Brewless

Usage:
  brewless-backup recover [location] <command> [options]

Location (one of):
  --kit FILE                 recovery.json from the root of a destination
  --destination ULID         which repository of the kit (default: the primary)
  --repo s3:https://ENDPOINT/BUCKET/PREFIX --region REGION [--path-style]

Commands:
  snapshots                  list recovery points
  database NAME              restore a database dump
      --point run:ID         (default: the newest)
      --output FILE          write the SQL to FILE ("-" for stdout), or
      --psql CONNSTRING      load it with psql (extensions from meta.json first)
  bucket NAME                restore a bucket
      --point run:ID
      --target-dir DIR       restore the objects as files, or
      --to s3://BUCKET/PREFIX --to-endpoint URL --to-region REGION [--to-path-style]
                             write them to a bucket with their metadata
                             (TO_AWS_ACCESS_KEY_ID/TO_AWS_SECRET_ACCESS_KEY, default the same key)
  config                     restore config/ (env-snapshot.json, env.dotenv)
      --point run:ID --target-dir DIR
  check                      verify the repository (restic check --read-data-subset 5%)

Keys:
  AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY   a key that can read the bucket (asked when unset)
  RESTIC_PASSWORD or RESTIC_PASSWORD_FILE    the recovery key (asked when unset)
`

type location struct {
	url, region string
	pathStyle   bool
	kit         *contract.Recovery
}

// Main runs the recover command and returns the exit code.
func Main(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("recover", flag.ContinueOnError)
	fs.SetOutput(stderr)
	kitPath := fs.String("kit", "", "")
	dest := fs.String("destination", "", "")
	repoURL := fs.String("repo", "", "")
	region := fs.String("region", "", "")
	pathStyle := fs.Bool("path-style", false, "")
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	if err := fs.Parse(args); err != nil {
		return 5
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fs.Usage()
		return 5
	}
	loc, err := resolve(*kitPath, *dest, *repoURL, *region, *pathStyle)
	if err != nil {
		fmt.Fprintln(stderr, "recover:", err)
		return 5
	}
	repo, err := open(loc, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "recover:", scrub.Default.String(err.Error()))
		return 5
	}
	cmd, cargs := rest[0], rest[1:]
	switch cmd {
	case "snapshots":
		err = snapshots(ctx, repo, stdout)
	case "database":
		err = database(ctx, repo, cargs, stdout, stderr)
	case "bucket":
		err = bucketCmd(ctx, repo, cargs, stdout, stderr)
	case "config":
		err = configCmd(ctx, repo, cargs, stdout)
	case "check":
		err = repo.Check(ctx, "5%", false)
		if err == nil {
			fmt.Fprintln(stdout, "repository is consistent")
		}
	default:
		fs.Usage()
		return 5
	}
	if err != nil {
		fmt.Fprintln(stderr, "recover:", scrub.Default.String(err.Error()))
		return 3
	}
	return 0
}

func resolve(kitPath, dest, repoURL, region string, pathStyle bool) (*location, error) {
	if repoURL != "" {
		return &location{url: repoURL, region: region, pathStyle: pathStyle}, nil
	}
	if kitPath == "" {
		if _, err := os.Stat("recovery.json"); err == nil {
			kitPath = "recovery.json"
		} else {
			return nil, errors.New("give --kit recovery.json or --repo")
		}
	}
	b, err := os.ReadFile(kitPath)
	if err != nil {
		return nil, err
	}
	if err := contract.CheckVersion("recovery.json", b); err != nil {
		return nil, err
	}
	var k contract.Recovery
	if err := json.Unmarshal(b, &k); err != nil {
		return nil, err
	}
	if k.Layout > version.Layout {
		return nil, fmt.Errorf("recovery.json has layout %d; this brewless-backup reads up to %d: use a newer release", k.Layout, version.Layout)
	}
	for _, r := range k.Repositories {
		if (dest == "" && r.Role == "primary") || r.Destination == dest {
			return &location{url: "s3:" + strings.TrimRight(r.Endpoint, "/") + "/" + r.Bucket + "/" + strings.Trim(r.Prefix, "/"),
				region: r.Region, pathStyle: r.PathStyle || r.Kind == "bunny", kit: &k}, nil
		}
	}
	return nil, fmt.Errorf("no repository %q in the kit", dest)
}

func ask(prompt string, secret bool, stderr io.Writer) (string, error) {
	fmt.Fprint(stderr, prompt)
	if secret && term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(stderr)
		return strings.TrimSpace(string(b)), err
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.TrimSpace(line), err
}

func open(loc *location, stderr io.Writer) (*restic.Repo, error) {
	ak, sk := os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY")
	var err error
	s3repo := strings.HasPrefix(loc.url, "s3:")
	if ak == "" && s3repo {
		if ak, err = ask("Access key: ", false, stderr); err != nil {
			return nil, err
		}
	}
	if sk == "" && s3repo {
		if sk, err = ask("Secret key: ", true, stderr); err != nil {
			return nil, err
		}
	}
	pw := os.Getenv("RESTIC_PASSWORD")
	if f := os.Getenv("RESTIC_PASSWORD_FILE"); pw == "" && f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		pw = strings.TrimSpace(string(b))
	}
	if pw == "" {
		if pw, err = ask("Recovery key: ", true, stderr); err != nil {
			return nil, err
		}
	}
	scrub.Default.Add(sk, pw)
	lookup := "dns"
	if loc.pathStyle {
		lookup = "path"
	}
	opts := []string{"s3.bucket-lookup=" + lookup}
	if loc.region != "" {
		opts = append(opts, "s3.region="+loc.region)
	}
	return &restic.Repo{URL: loc.url, Password: pw, Options: opts,
		Env: []string{"AWS_ACCESS_KEY_ID=" + ak, "AWS_SECRET_ACCESS_KEY=" + sk}}, nil
}

func snapshots(ctx context.Context, repo *restic.Repo, out io.Writer) error {
	snaps, err := repo.Snapshots(ctx, "bb")
	if err != nil {
		return err
	}
	type point struct {
		run   string
		at    string
		items []string
	}
	pts := map[string]*point{}
	for _, s := range snaps {
		run, _ := s.Tag("run")
		p := pts[run]
		if p == nil {
			p = &point{run: run, at: s.Time.UTC().Format("2006-01-02 15:04")}
			pts[run] = p
		}
		kind, _ := s.Tag("kind")
		part, _ := s.Tag("part")
		label := kind + ":" + s.Name()
		if part != "" {
			label += " (" + part + ")"
		}
		if s.HasTag("pinned") {
			label += " [pinned]"
		}
		p.items = append(p.items, label)
	}
	list := make([]*point, 0, len(pts))
	for _, p := range pts {
		list = append(list, p)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].at > list[j].at })
	tw := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "POINT\tTIME (UTC)\tSNAPSHOTS")
	for _, p := range list {
		fmt.Fprintf(tw, "run:%s\t%s\t%s\n", p.run, p.at, strings.Join(p.items, "; "))
	}
	return tw.Flush()
}

// pick returns the snapshots of a name in a point (newest point by default).
func pick(ctx context.Context, repo *restic.Repo, kind, name, point string) ([]restic.Snapshot, error) {
	tags := []string{"bb", "kind:" + kind}
	if point != "" {
		tags = append(tags, "run:"+strings.TrimPrefix(point, "run:"))
	}
	snaps, err := repo.Snapshots(ctx, tags...)
	if err != nil {
		return nil, err
	}
	var match []restic.Snapshot
	for _, s := range snaps {
		for _, p := range s.Paths {
			p = restic.LayoutPath(p)
			if (kind == "database" && (p == "db/"+name+".sql" || p == "db/"+name+".meta.json" || p == "db/"+name+".dump")) ||
				(kind == "bucket" && (p == "buckets/"+name || strings.HasPrefix(p, "buckets/"+name+"/"))) ||
				kind == "config" {
				match = append(match, s)
				break
			}
		}
	}
	if len(match) == 0 {
		return nil, fmt.Errorf("no %s snapshot of %q", kind, name)
	}
	if point == "" {
		run, _ := match[len(match)-1].Tag("run")
		var latest []restic.Snapshot
		for _, s := range match {
			if r, _ := s.Tag("run"); r == run {
				latest = append(latest, s)
			}
		}
		match = latest
	}
	return match, nil
}

func database(ctx context.Context, repo *restic.Repo, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("database", flag.ContinueOnError)
	point := fs.String("point", "", "")
	output := fs.String("output", "", "")
	psql := fs.String("psql", "", "")
	name, rest := firstArg(args)
	if err := fs.Parse(rest); err != nil || name == "" {
		return errors.New("usage: database NAME [--point run:ID] (--output FILE | --psql CONNSTRING)")
	}
	snaps, err := pick(ctx, repo, "database", name, *point)
	if err != nil {
		return err
	}
	var data, meta *restic.Snapshot
	for i := range snaps {
		switch part, _ := snaps[i].Tag("part"); part {
		case "meta":
			meta = &snaps[i]
		default:
			data = &snaps[i]
		}
	}
	if data == nil {
		return errors.New("no data snapshot in that point")
	}
	if meta != nil {
		fmt.Fprintln(stderr, "meta.json of this dump:")
		var buf strings.Builder
		_ = repo.Dump(ctx, meta.ID, "/db/"+name+".meta.json", &buf, false)
		fmt.Fprintln(stderr, buf.String())
	}
	switch {
	case *psql != "":
		if meta != nil {
			var buf strings.Builder
			if err := repo.Dump(ctx, meta.ID, "/db/"+name+".meta.json", &buf, false); err == nil {
				var m struct {
					Extensions []struct{ Name string } `json:"extensions"`
				}
				if json.Unmarshal([]byte(buf.String()), &m) == nil {
					for _, e := range m.Extensions {
						c := exec.CommandContext(ctx, "psql", *psql, "-X", "-q", "-c", `CREATE EXTENSION IF NOT EXISTS "`+e.Name+`"`)
						c.Stderr = stderr
						_ = c.Run()
					}
				}
			}
		}
		c := exec.CommandContext(ctx, "psql", *psql, "-X", "-q", "-v", "ON_ERROR_STOP=1")
		c.Stderr, c.Stdout = stderr, stdout
		in, err := c.StdinPipe()
		if err != nil {
			return err
		}
		if err := c.Start(); err != nil {
			return err
		}
		major := 0
		if v, err := exec.CommandContext(ctx, "psql", *psql, "-X", "-At", "-c", "show server_version_num").Output(); err == nil {
			var n int
			_, _ = fmt.Sscanf(strings.TrimSpace(string(v)), "%d", &n)
			major = n / 10000
		}
		fw := db.CompatWriter(in, major)
		derr := repo.Dump(ctx, data.ID, "/"+restic.LayoutPath(data.Paths[0]), fw, false)
		if derr == nil {
			derr = db.Flush(fw)
		}
		in.Close()
		if werr := c.Wait(); werr != nil {
			return fmt.Errorf("psql: %w", werr)
		}
		return derr
	case *output == "-":
		return repo.Dump(ctx, data.ID, "/"+restic.LayoutPath(data.Paths[0]), stdout, false)
	case *output != "":
		f, err := os.OpenFile(*output, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		if err := repo.Dump(ctx, data.ID, "/"+restic.LayoutPath(data.Paths[0]), f, false); err != nil {
			return err
		}
		fmt.Fprintln(stderr, "written to", *output)
		return nil
	}
	return errors.New("give --output FILE or --psql CONNSTRING")
}

func firstArg(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

func bucketCmd(ctx context.Context, repo *restic.Repo, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bucket", flag.ContinueOnError)
	point := fs.String("point", "", "")
	dir := fs.String("target-dir", "", "")
	to := fs.String("to", "", "")
	toEndpoint := fs.String("to-endpoint", "", "")
	toRegion := fs.String("to-region", "", "")
	toPath := fs.Bool("to-path-style", false, "")
	name, rest := firstArg(args)
	if err := fs.Parse(rest); err != nil || name == "" {
		return errors.New("usage: bucket NAME [--point run:ID] (--target-dir DIR | --to s3://BUCKET/PREFIX --to-endpoint URL --to-region REGION)")
	}
	snaps, err := pick(ctx, repo, "bucket", name, *point)
	if err != nil {
		return err
	}
	switch {
	case *dir != "":
		for _, s := range snaps {
			if err := repo.Restore(ctx, s.ID, *dir, nil); err != nil {
				return err
			}
		}
		fmt.Fprintf(stdout, "restored to %s/buckets/%s (metadata: %s/manifest/%s.jsonl)\n", *dir, name, *dir, name)
		return nil
	case *to != "":
		u, err := url.Parse(*to)
		if err != nil || u.Scheme != "s3" {
			return errors.New("--to must be s3://BUCKET/PREFIX")
		}
		ak, sk := os.Getenv("TO_AWS_ACCESS_KEY_ID"), os.Getenv("TO_AWS_SECRET_ACCESS_KEY")
		if ak == "" {
			for _, e := range repo.Env {
				if v, ok := strings.CutPrefix(e, "AWS_ACCESS_KEY_ID="); ok {
					ak = v
				}
				if v, ok := strings.CutPrefix(e, "AWS_SECRET_ACCESS_KEY="); ok {
					sk = v
				}
			}
		}
		if *toEndpoint == "" || *toRegion == "" {
			return errors.New("--to needs --to-endpoint and --to-region")
		}
		dst := s3.New(*toEndpoint, *toRegion, ak, sk, *toPath)
		prefix := strings.TrimPrefix(u.Path, "/")
		if prefix != "" && !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		objects, n, _, err := runner.StreamBucketRestore(ctx, repo, snaps, dst, u.Host, prefix, nil, strings.Contains(*toEndpoint, "bunnycdn"))
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "restored %d objects (%d bytes) to %s\n", objects, n, *to)
		return nil
	}
	return errors.New("give --target-dir DIR or --to s3://BUCKET/PREFIX")
}

func configCmd(ctx context.Context, repo *restic.Repo, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	point := fs.String("point", "", "")
	dir := fs.String("target-dir", "", "")
	if err := fs.Parse(args); err != nil || *dir == "" {
		return errors.New("usage: config [--point run:ID] --target-dir DIR")
	}
	snaps, err := pick(ctx, repo, "config", "", *point)
	if err != nil {
		return err
	}
	if err := repo.Restore(ctx, snaps[len(snaps)-1].ID, *dir, nil); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "restored to %s/config (env.dotenv holds secrets: keep it safe)\n", *dir)
	return nil
}
