// Package s3 is a small S3 client that signs its own requests (SigV4), as
// the contract asks. It covers what the runner needs: objects in the state
// bucket and on destinations, listing a source bucket for the metadata
// manifest, the capability test and streaming uploads for restores and
// downloads. restic and rclone use their own clients.
package s3

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Client talks to one endpoint with one key.
type Client struct {
	Endpoint  string // https://s3.fr-par.scw.cloud
	Region    string
	AccessKey string
	SecretKey string
	PathStyle bool
	HTTP      *http.Client
	now       func() time.Time
}

// New returns a client.
func New(endpoint, region, accessKey, secretKey string, pathStyle bool) *Client {
	return &Client{
		Endpoint: strings.TrimRight(endpoint, "/"), Region: region,
		AccessKey: accessKey, SecretKey: secretKey, PathStyle: pathStyle,
		HTTP: &http.Client{Timeout: 0},
	}
}

// ScalewayEndpoint is the S3 endpoint of a Scaleway region.
func ScalewayEndpoint(region string) string { return "https://s3." + region + ".scw.cloud" }

// Error is an S3 error response.
type Error struct {
	Status  int
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

func (e *Error) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("s3: HTTP %d", e.Status)
	}
	return fmt.Sprintf("s3: HTTP %d %s: %s", e.Status, e.Code, e.Message)
}

// IsNotFound reports a missing object or bucket.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && (e.Status == 404 || e.Code == "NoSuchKey")
}

// IsStatus reports an S3 error with that HTTP status.
func IsStatus(err error, status int) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == status
}

// IsDenied reports 401/403.
func IsDenied(err error) bool {
	var e *Error
	return errors.As(err, &e) && (e.Status == 401 || e.Status == 403)
}

const unsigned = "UNSIGNED-PAYLOAD"

func (c *Client) url(bucket, key string, q url.Values) (*url.URL, error) {
	u, err := url.Parse(c.Endpoint)
	if err != nil {
		return nil, err
	}
	p := "/"
	if bucket != "" {
		if c.PathStyle {
			p = "/" + bucket + "/" + key
		} else {
			u.Host = bucket + "." + u.Host
			p = "/" + key
		}
	}
	u.Path = p
	u.RawPath = encodePath(p)
	if q != nil {
		u.RawQuery = canonicalQuery(q)
	}
	return u, nil
}

// encodePath encodes every byte except unreserved characters and "/".
func encodePath(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		ch := p[i]
		if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') ||
			ch == '-' || ch == '_' || ch == '.' || ch == '~' || ch == '/' {
			b.WriteByte(ch)
		} else {
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

func encodeQueryPart(s string) string {
	return strings.ReplaceAll(encodePath(s), "/", "%2F")
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, encodeQueryPart(k)+"="+encodeQueryPart(v))
		}
	}
	return strings.Join(parts, "&")
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

func (c *Client) sign(req *http.Request, payloadHash string) {
	now := time.Now().UTC()
	if c.now != nil {
		now = c.now().UTC()
	}
	amzDate := now.Format("20060102T150405Z")
	date := now.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	req.Header.Set("Host", req.URL.Host)

	names := []string{}
	for k := range req.Header {
		lk := strings.ToLower(k)
		if lk == "host" || lk == "content-type" || lk == "content-md5" || strings.HasPrefix(lk, "x-amz-") ||
			lk == "if-match" || lk == "if-none-match" || lk == "range" {
			names = append(names, lk)
		}
	}
	sort.Strings(names)
	var ch strings.Builder
	for _, n := range names {
		v := req.Header.Get(n)
		if n == "host" {
			v = req.URL.Host
		}
		ch.WriteString(n + ":" + strings.Join(strings.Fields(v), " ") + "\n")
	}
	signed := strings.Join(names, ";")
	cr := strings.Join([]string{
		req.Method,
		req.URL.EscapedPath(),
		req.URL.RawQuery,
		ch.String(),
		signed,
		payloadHash,
	}, "\n")
	scope := date + "/" + c.Region + "/s3/aws4_request"
	sum := sha256.Sum256([]byte(cr))
	sts := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	k := hmacSHA256([]byte("AWS4"+c.SecretKey), date)
	k = hmacSHA256(k, c.Region)
	k = hmacSHA256(k, "s3")
	k = hmacSHA256(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(k, sts))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", c.AccessKey, scope, signed, sig))
}

// request sends one signed request. body may be nil. When body is a
// *bytes.Reader the payload is hashed and Content-MD5 is set (Object Lock
// buckets require it); otherwise the payload is unsigned (over TLS).
func (c *Client) request(ctx context.Context, method, bucket, key string, q url.Values, h http.Header, body io.Reader, size int64) (*http.Response, error) {
	u, err := c.url(bucket, key, q)
	if err != nil {
		return nil, err
	}
	payloadHash := unsigned
	rdr := body
	if body == nil {
		sum := sha256.Sum256(nil)
		payloadHash = hex.EncodeToString(sum[:])
		size = 0
	} else if br, ok := body.(*bytes.Reader); ok {
		b := make([]byte, br.Len())
		if _, err := io.ReadFull(br, b); err != nil {
			return nil, err
		}
		sum := sha256.Sum256(b)
		payloadHash = hex.EncodeToString(sum[:])
		m := md5.Sum(b)
		if h == nil {
			h = http.Header{}
		}
		h.Set("Content-MD5", base64.StdEncoding.EncodeToString(m[:]))
		rdr = bytes.NewReader(b)
		size = int64(len(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rdr)
	if err != nil {
		return nil, err
	}
	req.URL = u
	for k, vs := range h {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if body != nil {
		req.ContentLength = size
		if size == 0 {
			req.Body = http.NoBody
		}
	}
	c.sign(req, payloadHash)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode != 304 {
		defer resp.Body.Close()
		e := &Error{Status: resp.StatusCode}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		_ = xml.Unmarshal(b, e)
		return nil, e
	}
	return resp, nil
}

// Object is what GetObject returns.
type Object struct {
	Body io.ReadCloser
	ETag string
	Size int64
}

// Get reads an object.
func (c *Client) Get(ctx context.Context, bucket, key string) (*Object, error) {
	resp, err := c.request(ctx, http.MethodGet, bucket, key, nil, nil, nil, 0) //nolint:bodyclose // the caller closes Object.Body
	if err != nil {
		return nil, err
	}
	return &Object{Body: resp.Body, ETag: resp.Header.Get("ETag"), Size: resp.ContentLength}, nil
}

// GetBytes reads a whole object (for small documents).
func (c *Client) GetBytes(ctx context.Context, bucket, key string) ([]byte, string, error) {
	o, err := c.Get(ctx, bucket, key)
	if err != nil {
		return nil, "", err
	}
	defer o.Body.Close()
	b, err := io.ReadAll(io.LimitReader(o.Body, 64<<20))
	return b, o.ETag, err
}

// PutOptions are optional headers of a PUT.
type PutOptions struct {
	ContentType string
	IfMatch     string
	IfNoneMatch string
	Headers     http.Header // Cache-Control, Content-Disposition, x-amz-meta-*, …
}

// Put writes a small object from memory, with Content-MD5.
func (c *Client) Put(ctx context.Context, bucket, key string, data []byte, o *PutOptions) (string, error) {
	h := putHeaders(o)
	resp, err := c.request(ctx, http.MethodPut, bucket, key, nil, h, bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	return resp.Header.Get("ETag"), nil
}

func putHeaders(o *PutOptions) http.Header {
	h := http.Header{}
	if o == nil {
		return h
	}
	for k, vs := range o.Headers {
		for _, v := range vs {
			h.Add(k, v)
		}
	}
	if o.ContentType != "" {
		h.Set("Content-Type", o.ContentType)
	}
	if o.IfMatch != "" {
		h.Set("If-Match", o.IfMatch)
	}
	if o.IfNoneMatch != "" {
		h.Set("If-None-Match", o.IfNoneMatch)
	}
	return h
}

// Delete removes an object (on a versioned bucket: makes a delete marker).
func (c *Client) Delete(ctx context.Context, bucket, key string) error {
	resp, err := c.request(ctx, http.MethodDelete, bucket, key, nil, nil, nil, 0)
	if err != nil {
		if IsNotFound(err) {
			return nil
		}
		return err
	}
	resp.Body.Close()
	return nil
}

// DeleteVersion removes one version of an object. Under Object Lock it is
// refused until the retention ends (unless a governance bypass is given,
// which the runner never asks for).
func (c *Client) DeleteVersion(ctx context.Context, bucket, key, versionID string, bypassGovernance bool) error {
	h := http.Header{}
	if bypassGovernance {
		h.Set("X-Amz-Bypass-Governance-Retention", "true")
	}
	resp, err := c.request(ctx, http.MethodDelete, bucket, key, url.Values{"versionId": {versionID}}, h, nil, 0)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// Head returns the headers of an object.
func (c *Client) Head(ctx context.Context, bucket, key string) (http.Header, error) {
	h := http.Header{"X-Amz-Checksum-Mode": {"ENABLED"}}
	resp, err := c.request(ctx, http.MethodHead, bucket, key, nil, h, nil, 0)
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	return resp.Header, nil
}

// ListItem is one object of a listing.
type ListItem struct {
	Key               string    `xml:"Key"`
	LastModified      time.Time `xml:"LastModified"`
	ETag              string    `xml:"ETag"`
	Size              int64     `xml:"Size"`
	ChecksumAlgorithm string    `xml:"ChecksumAlgorithm"`
}

type listResult struct {
	Contents              []ListItem                `xml:"Contents"`
	CommonPrefixes        []struct{ Prefix string } `xml:"CommonPrefixes"`
	IsTruncated           bool                      `xml:"IsTruncated"`
	NextContinuationToken string                    `xml:"NextContinuationToken"`
}

// List calls fn for every object under prefix, in key order (ListObjectsV2).
func (c *Client) List(ctx context.Context, bucket, prefix string, fn func(ListItem) error) error {
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "max-keys": {"1000"}}
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := c.request(ctx, http.MethodGet, bucket, "", q, nil, nil, 0)
		if err != nil {
			return err
		}
		var r listResult
		err = xml.NewDecoder(resp.Body).Decode(&r)
		resp.Body.Close()
		if err != nil {
			return err
		}
		for _, it := range r.Contents {
			if err := fn(it); err != nil {
				return err
			}
		}
		if !r.IsTruncated || r.NextContinuationToken == "" {
			return nil
		}
		token = r.NextContinuationToken
	}
}

// Prefixes returns the top-level "directories" under prefix (delimiter "/").
func (c *Client) Prefixes(ctx context.Context, bucket, prefix string) ([]string, error) {
	var out []string
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "delimiter": {"/"}, "max-keys": {"1000"}}
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := c.request(ctx, http.MethodGet, bucket, "", q, nil, nil, 0)
		if err != nil {
			return nil, err
		}
		var r listResult
		err = xml.NewDecoder(resp.Body).Decode(&r)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		for _, p := range r.CommonPrefixes {
			out = append(out, p.Prefix)
		}
		if !r.IsTruncated || r.NextContinuationToken == "" {
			return out, nil
		}
		token = r.NextContinuationToken
	}
}

// Version is one entry of ListObjectVersions.
type Version struct {
	Key          string
	VersionID    string
	IsLatest     bool
	DeleteMarker bool
}

// ListVersions lists every version and delete marker under prefix.
func (c *Client) ListVersions(ctx context.Context, bucket, prefix string) ([]Version, error) {
	var out []Version
	keyMarker, verMarker := "", ""
	for {
		q := url.Values{"versions": {""}}
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		if keyMarker != "" {
			q.Set("key-marker", keyMarker)
			q.Set("version-id-marker", verMarker)
		}
		resp, err := c.request(ctx, http.MethodGet, bucket, "", q, nil, nil, 0)
		if err != nil {
			return nil, err
		}
		var r struct {
			Versions []struct {
				Key       string `xml:"Key"`
				VersionID string `xml:"VersionId"`
				IsLatest  bool   `xml:"IsLatest"`
			} `xml:"Version"`
			Markers []struct {
				Key       string `xml:"Key"`
				VersionID string `xml:"VersionId"`
				IsLatest  bool   `xml:"IsLatest"`
			} `xml:"DeleteMarker"`
			IsTruncated         bool   `xml:"IsTruncated"`
			NextKeyMarker       string `xml:"NextKeyMarker"`
			NextVersionIDMarker string `xml:"NextVersionIdMarker"`
		}
		err = xml.NewDecoder(resp.Body).Decode(&r)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		for _, v := range r.Versions {
			out = append(out, Version{Key: v.Key, VersionID: v.VersionID, IsLatest: v.IsLatest})
		}
		for _, v := range r.Markers {
			out = append(out, Version{Key: v.Key, VersionID: v.VersionID, IsLatest: v.IsLatest, DeleteMarker: true})
		}
		if !r.IsTruncated {
			return out, nil
		}
		keyMarker, verMarker = r.NextKeyMarker, r.NextVersionIDMarker
	}
}

// Versioning returns the bucket's versioning status ("Enabled", "Suspended" or "").
func (c *Client) Versioning(ctx context.Context, bucket string) (string, error) {
	resp, err := c.request(ctx, http.MethodGet, bucket, "", url.Values{"versioning": {""}}, nil, nil, 0)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var r struct {
		Status string `xml:"Status"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&r); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return r.Status, nil
}

// ObjectLock returns whether Object Lock is on and the default mode (lower case) and days.
func (c *Client) ObjectLock(ctx context.Context, bucket string) (bool, string, int, error) {
	resp, err := c.request(ctx, http.MethodGet, bucket, "", url.Values{"object-lock": {""}}, nil, nil, 0)
	if err != nil {
		var e *Error
		if errors.As(err, &e) && (e.Status == 404 || e.Code == "ObjectLockConfigurationNotFoundError" || e.Status == 501 || e.Code == "NotImplemented") {
			return false, "", 0, nil
		}
		return false, "", 0, err
	}
	defer resp.Body.Close()
	var r struct {
		ObjectLockEnabled string `xml:"ObjectLockEnabled"`
		Rule              struct {
			DefaultRetention struct {
				Mode  string `xml:"Mode"`
				Days  int    `xml:"Days"`
				Years int    `xml:"Years"`
			} `xml:"DefaultRetention"`
		} `xml:"Rule"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&r); err != nil && !errors.Is(err, io.EOF) {
		return false, "", 0, err
	}
	days := r.Rule.DefaultRetention.Days + 365*r.Rule.DefaultRetention.Years
	return r.ObjectLockEnabled == "Enabled", strings.ToLower(r.Rule.DefaultRetention.Mode), days, nil
}

// CreateBucket makes a bucket, optionally with Object Lock (tests and restore targets in tests).
func (c *Client) CreateBucket(ctx context.Context, bucket string, objectLock bool) error {
	h := http.Header{}
	if objectLock {
		h.Set("X-Amz-Bucket-Object-Lock-Enabled", "true")
	}
	resp, err := c.request(ctx, http.MethodPut, bucket, "", nil, h, nil, 0)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// PutVersioning switches versioning on.
func (c *Client) PutVersioning(ctx context.Context, bucket string) error {
	body := []byte(`<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>Enabled</Status></VersioningConfiguration>`)
	resp, err := c.request(ctx, http.MethodPut, bucket, "", url.Values{"versioning": {""}}, nil, bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// PutObjectLock sets the default retention (mode GOVERNANCE or COMPLIANCE).
func (c *Client) PutObjectLock(ctx context.Context, bucket, mode string, days int) error {
	body := []byte(fmt.Sprintf(`<ObjectLockConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention><Mode>%s</Mode><Days>%d</Days></DefaultRetention></Rule></ObjectLockConfiguration>`, strings.ToUpper(mode), days))
	resp, err := c.request(ctx, http.MethodPut, bucket, "", url.Values{"object-lock": {""}}, nil, bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// PartSize is the part size of streaming uploads. 16 MiB parts reach
// 160 GB within S3's 10,000 parts; larger parts are chosen from a size hint.
const PartSize = 16 << 20

// Upload streams r to an object, as one PUT when it fits in one part,
// otherwise as a multipart upload. sizeHint (or -1) picks the part size.
func (c *Client) Upload(ctx context.Context, bucket, key string, r io.Reader, sizeHint int64, o *PutOptions) (int64, error) {
	partSize := int64(PartSize)
	if sizeHint > 0 {
		for sizeHint/partSize >= 9000 {
			partSize *= 2
		}
	}
	return c.upload(ctx, bucket, key, r, partSize, o)
}

func (c *Client) upload(ctx context.Context, bucket, key string, r io.Reader, partSize int64, o *PutOptions) (int64, error) {
	first := make([]byte, partSize)
	n, err := io.ReadFull(r, first)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		_, err := c.Put(ctx, bucket, key, first[:n], o)
		return int64(n), err
	}
	if err != nil {
		return 0, err
	}
	uploadID, err := c.createMultipart(ctx, bucket, key, o)
	if err != nil {
		return 0, err
	}
	var parts []completedPart
	total := int64(0)
	buf := first[:n]
	num := 1
	for {
		etag, err := c.uploadPart(ctx, bucket, key, uploadID, num, buf)
		if err != nil {
			c.abortMultipart(context.Background(), bucket, key, uploadID)
			return total, err
		}
		parts = append(parts, completedPart{PartNumber: num, ETag: etag})
		total += int64(len(buf))
		num++
		next := make([]byte, partSize)
		m, rerr := io.ReadFull(r, next)
		if m == 0 && errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil && !errors.Is(rerr, io.ErrUnexpectedEOF) {
			c.abortMultipart(context.Background(), bucket, key, uploadID)
			return total, rerr
		}
		buf = next[:m]
		if errors.Is(rerr, io.ErrUnexpectedEOF) {
			etag, err := c.uploadPart(ctx, bucket, key, uploadID, num, buf)
			if err != nil {
				c.abortMultipart(context.Background(), bucket, key, uploadID)
				return total, err
			}
			parts = append(parts, completedPart{PartNumber: num, ETag: etag})
			total += int64(len(buf))
			break
		}
	}
	if err := c.completeMultipart(ctx, bucket, key, uploadID, parts); err != nil {
		c.abortMultipart(context.Background(), bucket, key, uploadID)
		return total, err
	}
	return total, nil
}

type completedPart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

func (c *Client) createMultipart(ctx context.Context, bucket, key string, o *PutOptions) (string, error) {
	h := putHeaders(o)
	h.Del("If-Match")
	h.Del("If-None-Match")
	resp, err := c.request(ctx, http.MethodPost, bucket, key, url.Values{"uploads": {""}}, h, nil, 0)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var r struct {
		UploadID string `xml:"UploadId"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&r); err != nil {
		return "", err
	}
	return r.UploadID, nil
}

func (c *Client) uploadPart(ctx context.Context, bucket, key, uploadID string, num int, data []byte) (string, error) {
	q := url.Values{"partNumber": {strconv.Itoa(num)}, "uploadId": {uploadID}}
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt*attempt) * time.Second)
		}
		resp, err := c.request(ctx, http.MethodPut, bucket, key, q, nil, bytes.NewReader(data), int64(len(data)))
		if err != nil {
			lastErr = err
			if IsDenied(err) || ctx.Err() != nil {
				return "", err
			}
			continue
		}
		resp.Body.Close()
		return resp.Header.Get("ETag"), nil
	}
	return "", lastErr
}

func (c *Client) completeMultipart(ctx context.Context, bucket, key, uploadID string, parts []completedPart) error {
	type cmu struct {
		XMLName xml.Name        `xml:"CompleteMultipartUpload"`
		Parts   []completedPart `xml:"Part"`
	}
	body, _ := xml.Marshal(cmu{Parts: parts})
	resp, err := c.request(ctx, http.MethodPost, bucket, key, url.Values{"uploadId": {uploadID}}, nil, bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// S3 can answer 200 with an error in the body.
	b, _ := io.ReadAll(resp.Body)
	if bytes.Contains(b, []byte("<Error>")) {
		e := &Error{Status: 500}
		_ = xml.Unmarshal(b, e)
		return e
	}
	return nil
}

func (c *Client) abortMultipart(ctx context.Context, bucket, key, uploadID string) {
	resp, err := c.request(ctx, http.MethodDelete, bucket, key, url.Values{"uploadId": {uploadID}}, nil, nil, 0)
	if err == nil {
		resp.Body.Close()
	}
}

// MultipartProbe makes a two-part multipart upload and removes it again
// (capability test). Parts are 5 MiB, the S3 minimum for a non-last part.
func (c *Client) MultipartProbe(ctx context.Context, bucket, key string) error {
	data := bytes.Repeat([]byte{'b'}, 5<<20+1024)
	_, err := c.upload(ctx, bucket, key, &onlyReader{bytes.NewReader(data)}, 5<<20, nil)
	return err
}

// onlyReader hides *bytes.Reader so a stream is treated as a stream.
type onlyReader struct{ r io.Reader }

func (o *onlyReader) Read(p []byte) (int, error) { return o.r.Read(p) }

// Bucket is one entry of ListBuckets.
type Bucket struct {
	Name         string    `xml:"Name"`
	CreationDate time.Time `xml:"CreationDate"`
}

// ListBuckets lists the buckets the key's owner has at this endpoint (the
// test sweep; the runner never lists buckets).
func (c *Client) ListBuckets(ctx context.Context) ([]Bucket, error) {
	resp, err := c.request(ctx, http.MethodGet, "", "", nil, nil, nil, 0)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var r struct {
		Buckets []Bucket `xml:"Buckets>Bucket"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, err
	}
	return r.Buckets, nil
}

// DeleteBucket removes an empty bucket (the test sweep).
func (c *Client) DeleteBucket(ctx context.Context, bucket string) error {
	resp, err := c.request(ctx, http.MethodDelete, bucket, "", nil, nil, nil, 0)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// Upload is an unfinished multipart upload.
type Upload struct {
	Key      string `xml:"Key"`
	UploadID string `xml:"UploadId"`
}

// Uploads lists the unfinished multipart uploads of a bucket (first 1000).
func (c *Client) Uploads(ctx context.Context, bucket string) ([]Upload, error) {
	resp, err := c.request(ctx, http.MethodGet, bucket, "", url.Values{"uploads": {""}}, nil, nil, 0)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var r struct {
		Uploads []Upload `xml:"Upload"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&r); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return r.Uploads, nil
}

// AbortUpload abandons an unfinished multipart upload.
func (c *Client) AbortUpload(ctx context.Context, bucket string, u Upload) {
	c.abortMultipart(ctx, bucket, u.Key, u.UploadID)
}
