package scw

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// Cockpit: the Object Storage request log, read as a change feed for very
// large buckets (contract "Change feed", BL-403). The same API and query the
// malware runner reads (brewless/images malware).

// LogsURL finds the Loki address of the Scaleway-made logs of a project in a region.
func (c *Client) LogsURL(ctx context.Context, region, project string) (string, error) {
	q := url.Values{"project_id": {project}, "origin": {"scaleway"}, "types": {"logs"}}
	var out struct {
		DataSources []struct {
			URL  string `json:"url"`
			Type string `json:"type"`
		} `json:"data_sources"`
	}
	if err := c.do(ctx, http.MethodGet, "/cockpit/v1/regions/"+url.PathEscape(region)+"/data-sources", q, nil, &out); err != nil {
		return "", err
	}
	for _, d := range out.DataSources {
		if d.Type == "logs" && d.URL != "" {
			return strings.TrimRight(d.URL, "/"), nil
		}
	}
	return "", fmt.Errorf("no Scaleway logs data source in %s for this project", region)
}

// LogEntry is one Loki line.
type LogEntry struct {
	TS   int64 // nanoseconds
	Line string
}

// ChangeQuery is the LogQL of every request that wrote or removed an object of bucket.
func ChangeQuery(bucket string) string {
	return `{resource_type="object_storage_bucket", resource_id="` + strings.ReplaceAll(bucket, `"`, ``) + `"} | json | s3_call=~"PutObject|CopyObject|CompleteMultipartUpload|PostObject|DeleteObject|DeleteObjects|PutObjectTagging|PutObjectAcl" | http_status_code=~"2.."`
}

// QueryRange reads at most limit lines between start and end (nanoseconds), oldest first.
func (c *Client) QueryRange(ctx context.Context, lokiURL, query string, start, end int64, limit int) ([]LogEntry, error) {
	q := url.Values{
		"query":     {query},
		"start":     {strconv.FormatInt(start, 10)},
		"end":       {strconv.FormatInt(end, 10)},
		"limit":     {strconv.Itoa(limit)},
		"direction": {"forward"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, lokiURL+"/loki/api/v1/query_range?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	// Cockpit's Loki takes the IAM secret key as a bearer token.
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("X-Auth-Token", c.Token)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("loki: %w", redactToken(err, c.Token))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, &Error{Status: resp.StatusCode, Message: "loki query_range", Type: "loki"}
	}
	var out struct {
		Data struct {
			Result []struct {
				Values [][2]string `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("loki answer: %w", err)
	}
	var entries []LogEntry
	for _, s := range out.Data.Result {
		for _, v := range s.Values {
			ts, err := strconv.ParseInt(v[0], 10, 64)
			if err == nil {
				entries = append(entries, LogEntry{TS: ts, Line: v[1]})
			}
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].TS < entries[j].TS })
	return entries, nil
}

// ChangedKey reads the object key of a log line. ok is false for a line
// without a key (a form upload, a multi-object delete): the caller then
// cannot tell which part of the bucket changed.
func ChangedKey(line string) (key string, ok bool) {
	var l struct {
		URI  string `json:"URI"`
		Call string `json:"s3_call"`
	}
	if err := json.Unmarshal([]byte(line), &l); err != nil || l.Call == "PostObject" || l.Call == "DeleteObjects" {
		return "", false
	}
	u := l.URI
	if i := strings.IndexByte(u, '?'); i >= 0 {
		u = u[:i]
	}
	u = strings.TrimPrefix(u, "/")
	k, err := url.PathUnescape(u)
	if err != nil || k == "" {
		return "", false
	}
	return k, true
}

func redactToken(err error, token string) error {
	if token == "" || !strings.Contains(err.Error(), token) {
		return err
	}
	return fmt.Errorf("%s", strings.ReplaceAll(err.Error(), token, "[redacted]"))
}
