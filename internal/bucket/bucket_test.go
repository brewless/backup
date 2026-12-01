package bucket

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/brewless/backup/internal/s3"
	"github.com/brewless/backup/internal/s3/s3test"
)

func TestExclusions(t *testing.T) {
	x := ParseExclusions([]string{"cache/", "*.tmp", "logs/**/*.gz", "thumbs", "img/{a,b}.png"})
	in := map[string]bool{
		"cache/x.jpg": true, "cache/": true, "a/b/c.tmp": true, "c.tmp": true, "logs/2026/12/x.gz": true,
		"thumbs": true, "thumbs/1.jpg": true, "img/a.png": true, "img/b.png": true,
		"cachex/y": false, "a/c.tmp2": false, "logs/x.txt": false, "thumbsx": false, "img/c.png": false, "docs/cache/x": false,
	}
	for k, want := range in {
		if got := x.Excluded(k); got != want {
			t.Errorf("%s: got %v want %v", k, got, want)
		}
	}
	f := strings.Join(x.RcloneFilters(), " ")
	for _, want := range []string{"--exclude /cache/**", "--exclude *.tmp", "--exclude /logs/**/*.gz", "--exclude /thumbs", "--exclude /thumbs/**"} {
		if !strings.Contains(f, want) {
			t.Errorf("filters %q lack %q", f, want)
		}
	}
}

type countingHead struct {
	*s3.Client
	heads int
}

func (c *countingHead) Head(ctx context.Context, b, k string) (http.Header, error) {
	c.heads++
	return c.Client.Head(ctx, b, k)
}

// Only new or changed objects get a HEAD; the rest is copied from the
// previous manifest.
func TestManifestIncremental(t *testing.T) {
	srv := s3test.New()
	defer srv.Close()
	srv.Bucket("src")
	for i, k := range []string{"a.jpg", "b.jpg", "c.tmp", "dir/d.txt"} {
		h := http.Header{"Content-Type": {"image/jpeg"}, "X-Amz-Meta-Owner": {"u" + string(rune('0'+i))}, "Cache-Control": {"max-age=60"}}
		srv.PutObject("src", k, []byte(strings.Repeat("x", i+1)), h)
	}
	c := &countingHead{Client: s3.New(srv.URL, "fr-par", "a", "s", true)}
	x := ParseExclusions([]string{"*.tmp"})
	var first bytes.Buffer
	st, err := WriteManifest(context.Background(), c, "src", "", x, nil, &first)
	if err != nil {
		t.Fatal(err)
	}
	if st.Objects != 3 || st.Heads != 3 || c.heads != 3 {
		t.Fatalf("%+v heads %d", st, c.heads)
	}
	if !strings.Contains(first.String(), `"content_type":"image/jpeg"`) || !strings.Contains(first.String(), `"metadata":{"owner":"u0"}`) {
		t.Fatal(first.String())
	}
	prev, err := ReadManifest(bytes.NewReader(first.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	srv.PutObject("src", "b.jpg", []byte("changed!"), http.Header{"Content-Type": {"image/png"}})
	c.heads = 0
	var second bytes.Buffer
	st, err = WriteManifest(context.Background(), c, "src", "", x, prev, &second)
	if err != nil {
		t.Fatal(err)
	}
	if st.Heads != 1 || st.Reused != 2 || c.heads != 1 {
		t.Fatalf("second run: %+v heads %d", st, c.heads)
	}
	m, _ := ReadManifest(&second)
	if *m["b.jpg"].ContentType != "image/png" || m["a.jpg"].Metadata["owner"] != "u0" {
		t.Fatalf("%+v", m)
	}
	h := m["a.jpg"].PutHeaders(true)
	if h.Get("Content-Type") != "image/jpeg" || h.Get("X-Amz-Meta-Owner") != "u0" || h.Get("Cache-Control") != "max-age=60" {
		t.Fatal(h)
	}
}

func TestShards(t *testing.T) {
	x := ParseExclusions([]string{"cache/"})
	got := Shards([]string{"cache/", "img/", "docs,x/"}, x)
	if strings.Join(got, "|") != "/|img/|docs,x/" {
		t.Fatal(got)
	}
	if ShardTag("docs,x/") != "shard:docs%2Cx/" {
		t.Fatal(ShardTag("docs,x/"))
	}
}
