// Package bucket is the bucket adapter's own logic: exclusions, the
// incremental metadata manifest and prefix shards. The mount and the
// restic call are in the runner.
package bucket

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/brewless/backup/internal/s3"
)

// ---- exclusions ----

// Rule is one entry of a plan item's "exclude":
//   - "cache/"      a prefix (ends in "/", no wildcards): everything under it;
//   - "*.tmp"       a pattern without "/": matched against the object's name in any folder;
//   - "logs/*.gz"   a pattern with "/": matched against the whole key ("**" crosses "/");
//   - "thumbs"      a bare name: that key, or everything under "thumbs/".
type Rule struct {
	Raw    string
	re     *regexp.Regexp
	prefix string
	exact  string
	base   bool
}

// Exclusions is a list of rules.
type Exclusions []Rule

const globChars = "*?[{"

// ParseExclusions compiles the plan's exclude list.
func ParseExclusions(list []string) Exclusions {
	var out Exclusions
	for _, raw := range list {
		e := strings.TrimPrefix(strings.TrimSpace(raw), "/")
		if e == "" {
			continue
		}
		r := Rule{Raw: e}
		switch {
		case !strings.ContainsAny(e, globChars) && strings.HasSuffix(e, "/"):
			r.prefix = e
		case !strings.ContainsAny(e, globChars):
			r.exact = e
			r.prefix = e + "/"
		case !strings.Contains(e, "/"):
			r.base = true
			r.re = regexp.MustCompile("^" + globToRegex(e) + "$")
		default:
			r.re = regexp.MustCompile("^" + globToRegex(e) + "$")
		}
		out = append(out, r)
	}
	return out
}

// globToRegex follows rclone's filter syntax: * and ? stay within a path
// segment, ** crosses segments, {a,b} is an alternative.
func globToRegex(g string) string {
	var b strings.Builder
	for i := 0; i < len(g); i++ {
		c := g[i]
		switch c {
		case '*':
			if i+1 < len(g) && g[i+1] == '*' {
				b.WriteString(".*")
				i++
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '[':
			j := strings.IndexByte(g[i:], ']')
			if j < 0 {
				b.WriteString(`\[`)
			} else {
				b.WriteString(g[i : i+j+1])
				i += j
			}
		case '{':
			j := strings.IndexByte(g[i:], '}')
			if j < 0 {
				b.WriteString(`\{`)
			} else {
				alts := strings.Split(g[i+1:i+j], ",")
				for k := range alts {
					alts[k] = regexp.QuoteMeta(alts[k])
				}
				b.WriteString("(" + strings.Join(alts, "|") + ")")
				i += j
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	return b.String()
}

// Excluded reports whether a key is excluded.
func (x Exclusions) Excluded(key string) bool {
	for _, r := range x {
		switch {
		case r.re != nil && r.base:
			name := key
			if i := strings.LastIndexByte(strings.TrimSuffix(key, "/"), '/'); i >= 0 {
				name = key[i+1:]
			}
			if r.re.MatchString(strings.TrimSuffix(name, "/")) {
				return true
			}
		case r.re != nil:
			if r.re.MatchString(key) {
				return true
			}
		default:
			if (r.exact != "" && key == r.exact) || (r.prefix != "" && strings.HasPrefix(key, r.prefix)) {
				return true
			}
		}
	}
	return false
}

// RcloneFilters returns the same rules as rclone filter flags for the mount.
func (x Exclusions) RcloneFilters() []string {
	var out []string
	for _, r := range x {
		switch {
		case r.re != nil && r.base:
			out = append(out, "--exclude", r.Raw)
		case r.re != nil:
			out = append(out, "--exclude", "/"+r.Raw)
		default:
			if r.exact != "" {
				out = append(out, "--exclude", "/"+r.exact)
			}
			out = append(out, "--exclude", "/"+r.prefix+"**")
		}
	}
	return out
}

// ---- manifest ----

// Line is one object of manifest/<bucket>.jsonl.
type Line struct {
	Key                string            `json:"key"`
	Size               int64             `json:"size"`
	LastModified       time.Time         `json:"last_modified"`
	ETag               string            `json:"etag"`
	ChecksumAlgorithm  *string           `json:"checksum_algorithm"`
	Checksum           *string           `json:"checksum"`
	ContentType        *string           `json:"content_type"`
	CacheControl       *string           `json:"cache_control"`
	ContentDisposition *string           `json:"content_disposition"`
	ContentEncoding    *string           `json:"content_encoding"`
	Metadata           map[string]string `json:"metadata"`
}

func (l Line) same(it s3.ListItem) bool {
	return l.Size == it.Size && l.LastModified.Equal(it.LastModified.UTC().Truncate(time.Second)) && l.ETag == strings.Trim(it.ETag, `"`)
}

// ReadManifest reads a previous manifest into a map by key.
func ReadManifest(r io.Reader) (map[string]Line, error) {
	out := map[string]Line{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		if len(strings.TrimSpace(sc.Text())) == 0 {
			continue
		}
		var l Line
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			return nil, err
		}
		out[l.Key] = l
	}
	return out, sc.Err()
}

// Stats counts what a manifest run did.
type Stats struct {
	Objects int64
	Bytes   int64
	Heads   int64
	Reused  int64
}

// Header reads metadata of one object (HEAD).
type Header interface {
	Head(ctx context.Context, bucket, key string) (http.Header, error)
	List(ctx context.Context, bucket, prefix string, fn func(s3.ListItem) error) error
}

// WriteManifest lists the bucket, skips excluded keys, and writes one line
// per object in key order. Objects whose (size, last_modified, etag) are
// the same as in prev are copied from prev without a HEAD.
func WriteManifest(ctx context.Context, c Header, bucket, prefix string, x Exclusions, prev map[string]Line, w io.Writer) (Stats, error) {
	var st Stats
	bw := bufio.NewWriterSize(w, 1<<20)
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)
	err := c.List(ctx, bucket, prefix, func(it s3.ListItem) error {
		if x.Excluded(it.Key) {
			return nil
		}
		st.Objects++
		st.Bytes += it.Size
		if old, ok := prev[it.Key]; ok && old.same(it) {
			st.Reused++
			return enc.Encode(old)
		}
		h, err := c.Head(ctx, bucket, it.Key)
		if err != nil {
			if s3.IsNotFound(err) { // deleted while listing
				st.Objects--
				st.Bytes -= it.Size
				return nil
			}
			return err
		}
		st.Heads++
		return enc.Encode(lineFrom(it, h))
	})
	if err != nil {
		return st, err
	}
	return st, bw.Flush()
}

func lineFrom(it s3.ListItem, h http.Header) Line {
	l := Line{
		Key: it.Key, Size: it.Size, LastModified: it.LastModified.UTC().Truncate(time.Second),
		ETag: strings.Trim(it.ETag, `"`), Metadata: map[string]string{},
	}
	opt := func(name string) *string {
		if v := h.Get(name); v != "" {
			return &v
		}
		return nil
	}
	l.ContentType = opt("Content-Type")
	l.CacheControl = opt("Cache-Control")
	l.ContentDisposition = opt("Content-Disposition")
	l.ContentEncoding = opt("Content-Encoding")
	if it.ChecksumAlgorithm != "" {
		a := it.ChecksumAlgorithm
		l.ChecksumAlgorithm = &a
	}
	for _, alg := range []string{"CRC32", "CRC32C", "CRC64NVME", "SHA1", "SHA256"} {
		if v := h.Get("X-Amz-Checksum-" + alg); v != "" {
			a, val := alg, v
			l.ChecksumAlgorithm, l.Checksum = &a, &val
			break
		}
	}
	for k, vs := range h {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-meta-") && len(vs) > 0 {
			l.Metadata[strings.TrimPrefix(lk, "x-amz-meta-")] = vs[0]
		}
	}
	return l
}

// PutHeaders turns a manifest line back into the headers of a PUT, for
// restores. Bunny refuses metadata keys with "_", so those are renamed with "-"
// when bunny is set (the manifest keeps the original).
func (l Line) PutHeaders(bunny bool) http.Header {
	h := http.Header{}
	set := func(k string, v *string) {
		if v != nil && *v != "" {
			h.Set(k, *v)
		}
	}
	set("Content-Type", l.ContentType)
	set("Cache-Control", l.CacheControl)
	set("Content-Disposition", l.ContentDisposition)
	set("Content-Encoding", l.ContentEncoding)
	keys := make([]string, 0, len(l.Metadata))
	for k := range l.Metadata {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		name := k
		if bunny {
			name = strings.ReplaceAll(name, "_", "-")
		}
		h.Set("X-Amz-Meta-"+name, l.Metadata[k])
	}
	return h
}

// ---- shards ----

// RootShard is the shard tag value for objects at the top of the bucket.
const RootShard = "/"

// ShardTag returns the restic tag for a shard; commas (restic's tag
// separator) are escaped.
func ShardTag(prefix string) string {
	return "shard:" + strings.ReplaceAll(prefix, ",", "%2C")
}

// Shards returns the top-level prefixes to snapshot separately, without
// those an exclusion removes whole. The root shard always comes first.
func Shards(prefixes []string, x Exclusions) []string {
	out := []string{RootShard}
	for _, p := range prefixes {
		if x.Excluded(p) && x.Excluded(p+"x") {
			continue
		}
		out = append(out, p)
	}
	return out
}

// FormatSize is a human size for RECOVERY.md and logs.
func FormatSize(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	f := float64(n)
	i := 0
	for f >= 1000 && i < len(units)-1 {
		f /= 1000
		i++
	}
	if i == 0 {
		return strconv.FormatInt(n, 10) + " B"
	}
	return strconv.FormatFloat(f, 'f', 1, 64) + " " + units[i]
}
