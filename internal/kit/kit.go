// Package kit generates the Recovery Kit: recovery.json (schema
// recovery.schema.json) and RECOVERY.md, written at the root of every
// destination after each successful run. Neither holds a key or a password.
package kit

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"path"
	"sort"
	"strings"
	"text/template"
	"time"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/restic"
	"github.com/brewless/backup/internal/version"
)

//go:embed RECOVERY.md.tmpl
var mdTemplate string

// Root returns the key prefix where the kit lives for a destination: the
// parent of the repository prefix ("repo" → bucket root, "a/b" → "a/").
func Root(prefix string) string {
	p := strings.Trim(prefix, "/")
	d := path.Dir(p)
	if d == "." || d == "/" || d == "" {
		return ""
	}
	return d + "/"
}

// Input is what the kit is built from.
type Input struct {
	Plan         *contract.Plan
	EnvSnapshot  *contract.EnvSnapshot
	Repositories []contract.RecoveryRepo
	Snapshots    []restic.Snapshot // of the primary, all of this environment
	Metas        map[string]DBMeta // by item id, of this run
	Tools        map[string]string
	Now          time.Time
	Previous     *contract.Recovery // the last kit, for database facts of items not in this run
	BuildBytes   int64              // the size of this run's build context, 0 when unknown
}

// DBMeta is what the kit keeps of a database's meta.json.
type DBMeta struct {
	ServerVersion string
	Extensions    []contract.Extension
	Encoding      string
	Bytes         int64
}

// Build makes recovery.json.
func Build(in Input) *contract.Recovery {
	p := in.Plan
	r := &contract.Recovery{
		Version: 1, Layout: version.Layout, WrittenAt: contract.Time(in.Now), Runner: version.Version,
		Organisation: p.Organisation, Application: p.Application, Environment: p.Environment,
		EnvironmentSlug: p.EnvironmentSlug, Repositories: in.Repositories,
		Points: []contract.RecoveryPoint{}, Databases: []contract.RecoveryDatabase{},
		Buckets: []contract.RecoveryBucket{}, NotIncluded: []contract.NotIncluded{}, Tools: in.Tools,
	}
	if r.Repositories == nil {
		r.Repositories = []contract.RecoveryRepo{}
	}
	items := map[string]contract.Item{}
	for _, it := range p.Items {
		items[it.ID] = it
	}

	// Recovery points: snapshots grouped by run tag, newest first.
	byRun := map[string]*contract.RecoveryPoint{}
	for _, s := range in.Snapshots {
		run, ok := s.Tag("run")
		if !ok {
			continue
		}
		pt := byRun[run]
		if pt == nil {
			pt = &contract.RecoveryPoint{RunID: run, At: contract.Time(s.Time), Snapshots: []contract.RecoverySnapshot{}}
			byRun[run] = pt
		}
		if s.Time.Before(pt.At) {
			pt.At = contract.Time(s.Time)
		}
		if s.HasTag("pinned") {
			pt.Pinned = true
		}
		itemID, _ := s.Tag("item")
		kind, _ := s.Tag("kind")
		part, _ := s.Tag("part")
		shard, _ := s.Tag("shard")
		name := s.Name()
		if it, ok := items[itemID]; ok {
			name = it.Name
			kind = it.Kind
		} else if kind == "database" {
			kind = contract.KindDatabase
		}
		// One database of an item with databases "all" (BL-398): its own name, as in db/<item>/<database>.sql.
		if db, ok := s.Tag("db"); ok {
			name += "/" + db
		}
		pt.Snapshots = append(pt.Snapshots, contract.RecoverySnapshot{Item: itemID, Kind: kind, Name: name, ID: s.ID, Part: part, Shard: shard})
	}
	for _, pt := range byRun {
		sort.Slice(pt.Snapshots, func(i, j int) bool {
			a, b := pt.Snapshots[i], pt.Snapshots[j]
			if a.Name != b.Name {
				return a.Name < b.Name
			}
			if a.Part != b.Part {
				return a.Part < b.Part
			}
			return a.Shard < b.Shard
		})
		r.Points = append(r.Points, *pt)
	}
	sort.Slice(r.Points, func(i, j int) bool { return r.Points[i].At.After(r.Points[j].At) })
	if len(r.Points) > 0 && in.EnvSnapshot != nil && in.EnvSnapshot.Release != nil {
		sha := in.EnvSnapshot.Release.GitSHA
		r.Points[0].GitSHA = &sha
	}

	prevDB := map[string]contract.RecoveryDatabase{}
	if in.Previous != nil {
		for _, d := range in.Previous.Databases {
			prevDB[d.Name] = d
		}
	}
	for _, it := range p.Items {
		switch {
		case it.IsDatabase():
			d := contract.RecoveryDatabase{Name: it.Name, Engine: it.Engine, Extensions: []contract.Extension{}, Path: "db/" + it.Name + ".sql"}
			if m, ok := in.Metas[it.ID]; ok {
				d.ServerVersion, d.Encoding, d.Bytes = m.ServerVersion, m.Encoding, m.Bytes
				if m.Extensions != nil {
					d.Extensions = m.Extensions
				}
			} else if old, ok := prevDB[it.Name]; ok {
				d.ServerVersion, d.Encoding, d.Bytes, d.Extensions = old.ServerVersion, old.Encoding, old.Bytes, old.Extensions
			}
			r.Databases = append(r.Databases, d)
		case it.Kind == contract.KindBucket:
			r.Buckets = append(r.Buckets, contract.RecoveryBucket{
				Name: it.Name, Region: it.Region, Manifest: "manifest/" + it.Name + ".jsonl",
				Path: "buckets/" + it.Name + "/", Sharded: it.Shard == "prefix",
			})
		}
	}
	for _, s := range append(append([]contract.Skipped{}, p.Excluded...), p.Unsupported...) {
		r.NotIncluded = append(r.NotIncluded, contract.NotIncluded{Name: s.Name, Kind: s.Kind, Reason: s.Reason})
	}
	r.Configuration = contract.RecoveryConfig{SecretsIncluded: p.Secrets}
	if in.EnvSnapshot != nil {
		r.Configuration.ManifestHash = in.EnvSnapshot.ManifestHash
		if in.EnvSnapshot.Release != nil {
			sha, img := in.EnvSnapshot.Release.GitSHA, in.EnvSnapshot.Release.Image
			r.Configuration.GitSHA, r.Configuration.Image = &sha, &img
		}
		if in.EnvSnapshot.Secret == nil {
			r.Configuration.SecretsIncluded = false
		}
	}
	r.Configuration.BuildContext = newestBuild(in)
	return r
}

// newestBuild describes the build context of the newest point that has one
// (BL-401): the source archive of its release, restored with restic dump.
func newestBuild(in Input) *contract.RecoveryBuildContext {
	var newest *restic.Snapshot
	for i := range in.Snapshots {
		s := &in.Snapshots[i]
		if k, _ := s.Tag("kind"); k != contract.KindBuild {
			continue
		}
		if newest == nil || s.Time.After(newest.Time) {
			newest = s
		}
	}
	if newest == nil {
		return nil
	}
	sha, _ := newest.Tag("git")
	bc := &contract.RecoveryBuildContext{GitSHA: sha, Path: "build/" + sha + ".tar", Tags: append([]string{}, newest.Tags...)}
	if in.BuildBytes > 0 {
		b := in.BuildBytes
		bc.Bytes = &b
	}
	return bc
}

// JSON encodes recovery.json and returns it with its hash (kit_hash).
func JSON(r *contract.Recovery) ([]byte, string) {
	b, _ := json.MarshalIndent(r, "", "  ")
	b = append(b, '\n')
	sum := sha256.Sum256(b)
	return b, "sha256:" + hex.EncodeToString(sum[:])
}

// Markdown renders RECOVERY.md for one destination.
func Markdown(r *contract.Recovery, here contract.RecoveryRepo) ([]byte, error) {
	t, err := template.New("recovery").Funcs(template.FuncMap{
		"repo": func(x contract.RecoveryRepo) string {
			return "s3:" + strings.TrimRight(x.Endpoint, "/") + "/" + x.Bucket + "/" + strings.Trim(x.Prefix, "/")
		},
		"lookup": func(x contract.RecoveryRepo) string {
			if x.PathStyle {
				return "path"
			}
			return "dns"
		},
		"date": func(t time.Time) string { return t.UTC().Format("2 January 2006 15:04 UTC") },
		"first": func(n int, pts []contract.RecoveryPoint) []contract.RecoveryPoint {
			if len(pts) > n {
				return pts[:n]
			}
			return pts
		},
		"deref": func(s *string) string {
			if s == nil {
				return "unknown"
			}
			return *s
		},
	}).Parse(mdTemplate)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	err = t.Execute(&b, map[string]any{"R": r, "Here": here})
	return b.Bytes(), err
}
