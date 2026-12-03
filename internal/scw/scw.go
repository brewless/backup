// Package scw calls the few Scaleway APIs the runner needs, with
// X-Auth-Token set to the runner's own secret key.
package scw

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultAPI is Scaleway's API.
const DefaultAPI = "https://api.scaleway.com"

// Client is an API client.
type Client struct {
	Base  string
	Token string
	HTTP  *http.Client
}

// New returns a client for base (DefaultAPI when empty).
func New(base, token string) *Client {
	if base == "" {
		base = DefaultAPI
	}
	return &Client{Base: strings.TrimRight(base, "/"), Token: token, HTTP: &http.Client{Timeout: 60 * time.Second}}
}

// Error is an API error.
type Error struct {
	Status  int
	Message string `json:"message"`
	Type    string `json:"type"`
}

func (e *Error) Error() string {
	return fmt.Sprintf("scaleway API HTTP %d %s: %s", e.Status, e.Type, e.Message)
}

// IsDenied reports 401/403.
func IsDenied(err error) bool {
	var e *Error
	return errors.As(err, &e) && (e.Status == 401 || e.Status == 403)
}

// IsNotFound reports 404.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == 404
}

func (c *Client) do(ctx context.Context, method, path string, q url.Values, in, out any) error {
	u := c.Base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("X-Auth-Token", c.Token)
	req.Header.Set("User-Agent", "brewless-backup")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 300 {
		e := &Error{Status: resp.StatusCode}
		_ = json.Unmarshal(b, e)
		return e
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

// Backup is a native backup of a Serverless SQL or Managed database.
type Backup struct {
	ID                   string     `json:"id"`
	Status               string     `json:"status"`
	CreatedAt            time.Time  `json:"created_at"`
	Size                 *int64     `json:"size"`
	DatabaseID           string     `json:"database_id"`
	DatabaseName         string     `json:"database_name"`
	InstanceID           string     `json:"instance_id"`
	DownloadURL          *string    `json:"download_url"`
	DownloadURLExpiresAt *time.Time `json:"download_url_expires_at"`
}

// ---- Serverless SQL (v1alpha1) ----

// ServerlessBackups lists a Serverless SQL database's backups, newest first.
func (c *Client) ServerlessBackups(ctx context.Context, region, databaseID string) ([]Backup, error) {
	var r struct {
		Backups []Backup `json:"backups"`
	}
	q := url.Values{"database_id": {databaseID}, "order_by": {"created_at_desc"}, "page_size": {"20"}}
	err := c.do(ctx, "GET", "/serverless-sqldb/v1alpha1/regions/"+region+"/backups", q, nil, &r)
	return r.Backups, err
}

// ServerlessExport asks for a download URL of a backup.
func (c *Client) ServerlessExport(ctx context.Context, region, backupID string) (*Backup, error) {
	var b Backup
	err := c.do(ctx, "POST", "/serverless-sqldb/v1alpha1/regions/"+region+"/backups/"+backupID+"/export", nil, struct{}{}, &b)
	return &b, err
}

// ServerlessBackup reads one backup.
func (c *Client) ServerlessBackup(ctx context.Context, region, backupID string) (*Backup, error) {
	var b Backup
	err := c.do(ctx, "GET", "/serverless-sqldb/v1alpha1/regions/"+region+"/backups/"+backupID, nil, nil, &b)
	return &b, err
}

// ServerlessDatabase is the part of a Serverless SQL database we need.
type ServerlessDatabase struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Endpoint string `json:"endpoint"`
	Status   string `json:"status"`
}

// ServerlessDatabaseGet reads a Serverless SQL database.
func (c *Client) ServerlessDatabaseGet(ctx context.Context, region, id string) (*ServerlessDatabase, error) {
	var d ServerlessDatabase
	err := c.do(ctx, "GET", "/serverless-sqldb/v1alpha1/regions/"+region+"/databases/"+id, nil, nil, &d)
	return &d, err
}

// ---- Managed Database (rdb v1) ----

// ManagedBackups lists an instance's backups, newest first.
func (c *Client) ManagedBackups(ctx context.Context, region, instanceID string) ([]Backup, error) {
	var r struct {
		Backups []Backup `json:"database_backups"`
	}
	q := url.Values{"instance_id": {instanceID}, "order_by": {"created_at_desc"}, "page_size": {"50"}}
	err := c.do(ctx, "GET", "/rdb/v1/regions/"+region+"/backups", q, nil, &r)
	return r.Backups, err
}

// ManagedExport prepares a download URL for a backup.
func (c *Client) ManagedExport(ctx context.Context, region, backupID string) (*Backup, error) {
	var b Backup
	err := c.do(ctx, "POST", "/rdb/v1/regions/"+region+"/backups/"+backupID+"/export", nil, struct{}{}, &b)
	return &b, err
}

// ManagedBackup reads one backup.
func (c *Client) ManagedBackup(ctx context.Context, region, backupID string) (*Backup, error) {
	var b Backup
	err := c.do(ctx, "GET", "/rdb/v1/regions/"+region+"/backups/"+backupID, nil, nil, &b)
	return &b, err
}

// ManagedDatabases lists the names of an instance's logical databases (BL-398).
func (c *Client) ManagedDatabases(ctx context.Context, region, instanceID string) ([]string, error) {
	var names []string
	for page := 1; page <= 50; page++ {
		var r struct {
			Databases []struct {
				Name string `json:"name"`
			} `json:"databases"`
		}
		q := url.Values{"page": {strconv.Itoa(page)}, "page_size": {"100"}}
		if err := c.do(ctx, "GET", "/rdb/v1/regions/"+region+"/instances/"+instanceID+"/databases", q, nil, &r); err != nil {
			return nil, err
		}
		for _, d := range r.Databases {
			names = append(names, d.Name)
		}
		if len(r.Databases) < 100 {
			break
		}
	}
	return names, nil
}

// Instance is the part of a Managed Database instance we need.
type Instance struct {
	ID        string `json:"id"`
	Engine    string `json:"engine"`
	Endpoints []struct {
		IP           *string   `json:"ip"`
		Hostname     *string   `json:"hostname"`
		Port         int       `json:"port"`
		LoadBalancer *struct{} `json:"load_balancer"`
	} `json:"endpoints"`
}

// PublicEndpoint returns host and port of the instance's public endpoint.
func (i *Instance) PublicEndpoint() (string, int, bool) {
	for _, e := range i.Endpoints {
		if e.LoadBalancer == nil {
			continue
		}
		if e.Hostname != nil && *e.Hostname != "" {
			return *e.Hostname, e.Port, true
		}
		if e.IP != nil {
			return *e.IP, e.Port, true
		}
	}
	return "", 0, false
}

// ManagedInstance reads an instance.
func (c *Client) ManagedInstance(ctx context.Context, region, id string) (*Instance, error) {
	var i Instance
	err := c.do(ctx, "GET", "/rdb/v1/regions/"+region+"/instances/"+id, nil, nil, &i)
	return &i, err
}

// ---- IAM ----

// APIKey is the owner of an access key.
type APIKey struct {
	AccessKey     string  `json:"access_key"`
	ApplicationID *string `json:"application_id"`
	UserID        *string `json:"user_id"`
}

// Principal returns the IAM principal of an access key, which is the user
// name for Serverless SQL.
func (c *Client) Principal(ctx context.Context, accessKey string) (string, error) {
	var k APIKey
	if err := c.do(ctx, "GET", "/iam/v1alpha1/api-keys/"+accessKey, nil, nil, &k); err != nil {
		return "", err
	}
	if k.ApplicationID != nil && *k.ApplicationID != "" {
		return *k.ApplicationID, nil
	}
	if k.UserID != nil && *k.UserID != "" {
		return *k.UserID, nil
	}
	return "", errors.New("api key has no principal")
}

// ---- Secret Manager (v1beta1) ----

// Secret is a Secret Manager secret as a list returns it.
type Secret struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	ProjectID string `json:"project_id"`
}

// FindSecret looks a secret up by name in a project. Only the runner key's
// second copy uses it (keymirror.go): the contract names that secret by
// name and region, not by id. The runner key itself is reached only by
// BB_RUNNER_KEY_SECRET_ID.
func (c *Client) FindSecret(ctx context.Context, region, projectID, name string) (*Secret, error) {
	var r struct {
		Secrets []Secret `json:"secrets"`
	}
	q := url.Values{"name": {name}}
	if projectID != "" {
		q.Set("project_id", projectID)
	}
	if err := c.do(ctx, "GET", "/secret-manager/v1beta1/regions/"+region+"/secrets", q, nil, &r); err != nil {
		return nil, err
	}
	for _, s := range r.Secrets {
		if s.Name == name {
			return &s, nil
		}
	}
	return nil, &Error{Status: 404, Message: "secret " + name + " not found"}
}

// AccessSecret reads a revision ("latest" or a number) of a secret.
func (c *Client) AccessSecret(ctx context.Context, region, secretID, revision string) ([]byte, error) {
	var r struct {
		Data string `json:"data"`
	}
	if err := c.do(ctx, "GET", "/secret-manager/v1beta1/regions/"+region+"/secrets/"+secretID+"/versions/"+revision+"/access", nil, nil, &r); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(r.Data)
}

// AccessSecretRevision reads a revision ("latest" or a number) of a secret
// and says which revision it was.
func (c *Client) AccessSecretRevision(ctx context.Context, region, secretID, revision string) ([]byte, int, error) {
	var r struct {
		Data     string `json:"data"`
		Revision int    `json:"revision"`
	}
	if err := c.do(ctx, "GET", "/secret-manager/v1beta1/regions/"+region+"/secrets/"+secretID+"/versions/"+revision+"/access", nil, nil, &r); err != nil {
		return nil, 0, err
	}
	d, err := base64.StdEncoding.DecodeString(r.Data)
	return d, r.Revision, err
}

// CreateSecretVersion stores a new version of a secret.
func (c *Client) CreateSecretVersion(ctx context.Context, region, secretID string, data []byte) (int, error) {
	in := map[string]any{"data": base64.StdEncoding.EncodeToString(data)}
	var r struct {
		Revision int `json:"revision"`
	}
	err := c.do(ctx, "POST", "/secret-manager/v1beta1/regions/"+region+"/secrets/"+secretID+"/versions", nil, in, &r)
	return r.Revision, err
}
