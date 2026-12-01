// Package s3test is an in-memory S3 server for unit tests: objects, listing,
// conditional PUT and the Authorization header recorded for inspection. It
// does not verify signatures; the integration tests use MinIO for that.
package s3test

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"time"
)

type object struct {
	data    []byte
	etag    string
	headers http.Header
	mod     time.Time
}

// Server is a fake S3 endpoint with path-style buckets.
type Server struct {
	*httptest.Server
	mu      sync.Mutex
	buckets map[string]map[string]*object
	// FailPut, when set, makes PUTs of keys with this suffix fail with 500.
	FailPut string
}

// New starts a server.
func New() *Server {
	s := &Server{buckets: map[string]map[string]*object{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

// Bucket makes a bucket.
func (s *Server) Bucket(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.buckets[name] == nil {
		s.buckets[name] = map[string]*object{}
	}
}

// PutObject stores an object directly.
func (s *Server) PutObject(bucket, key string, data []byte, h http.Header) {
	s.Bucket(bucket)
	s.mu.Lock()
	defer s.mu.Unlock()
	sum := md5.Sum(data)
	if h == nil {
		h = http.Header{}
	}
	s.buckets[bucket][key] = &object{data: data, etag: `"` + hex.EncodeToString(sum[:]) + `"`, headers: h, mod: time.Now().UTC().Truncate(time.Second)}
}

// Object returns an object's bytes, or nil.
func (s *Server) Object(bucket, key string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o := s.buckets[bucket][key]; o != nil {
		return o.data
	}
	return nil
}

// Keys lists the keys of a bucket.
func (s *Server) Keys(bucket string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k := range s.buckets[bucket] {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(path, "/")
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.buckets[bucket]
	if b == nil {
		writeErr(w, 404, "NoSuchBucket")
		return
	}
	if key == "" && r.Method == http.MethodGet {
		s.list(w, r, b)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		o := b[key]
		if o == nil {
			writeErr(w, 404, "NoSuchKey")
			return
		}
		for k, v := range o.headers {
			w.Header()[k] = v
		}
		w.Header().Set("ETag", o.etag)
		w.Header().Set("Last-Modified", o.mod.Format(http.TimeFormat))
		w.Header().Set("Content-Length", fmt.Sprint(len(o.data)))
		if r.Method == http.MethodGet {
			w.Write(o.data)
		}
	case http.MethodPut:
		if s.FailPut != "" && strings.HasSuffix(key, s.FailPut) {
			writeErr(w, 500, "InternalError")
			return
		}
		cur := b[key]
		if m := r.Header.Get("If-Match"); m != "" && (cur == nil || cur.etag != m) {
			writeErr(w, 412, "PreconditionFailed")
			return
		}
		if r.Header.Get("If-None-Match") == "*" && cur != nil {
			writeErr(w, 412, "PreconditionFailed")
			return
		}
		data, _ := io.ReadAll(r.Body)
		h := http.Header{}
		for k, v := range r.Header {
			lk := strings.ToLower(k)
			if lk == "content-type" || lk == "cache-control" || lk == "content-disposition" || lk == "content-encoding" || strings.HasPrefix(lk, "x-amz-meta-") {
				h[k] = v
			}
		}
		sum := md5.Sum(data)
		o := &object{data: data, etag: `"` + hex.EncodeToString(sum[:]) + `"`, headers: h, mod: time.Now().UTC().Truncate(time.Second)}
		b[key] = o
		w.Header().Set("ETag", o.etag)
	case http.MethodDelete:
		delete(b, key)
		w.WriteHeader(204)
	default:
		writeErr(w, 501, "NotImplemented")
	}
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, b map[string]*object) {
	prefix := r.URL.Query().Get("prefix")
	delim := r.URL.Query().Get("delimiter")
	type item struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Size         int    `xml:"Size"`
	}
	type cp struct {
		Prefix string `xml:"Prefix"`
	}
	var res struct {
		XMLName        xml.Name `xml:"ListBucketResult"`
		Contents       []item   `xml:"Contents"`
		CommonPrefixes []cp     `xml:"CommonPrefixes"`
		IsTruncated    bool     `xml:"IsTruncated"`
	}
	var keys []string
	for k := range b {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	seen := map[string]bool{}
	for _, k := range keys {
		if delim != "" {
			rest := strings.TrimPrefix(k, prefix)
			if i := strings.Index(rest, delim); i >= 0 {
				p := prefix + rest[:i+1]
				if !seen[p] {
					seen[p] = true
					res.CommonPrefixes = append(res.CommonPrefixes, cp{p})
				}
				continue
			}
		}
		o := b[k]
		res.Contents = append(res.Contents, item{Key: k, LastModified: o.mod.Format(time.RFC3339), ETag: o.etag, Size: len(o.data)})
	}
	w.Header().Set("Content-Type", "application/xml")
	xml.NewEncoder(w).Encode(res)
}

func writeErr(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
}
