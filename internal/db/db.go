// Package db holds the database adapters: the native export streamed
// through pg_restore, a direct pg_dump and mariadb-dump, and the meta.json
// that goes beside every dump. Passwords reach the tools through their
// environment (PGPASSWORD, MYSQL_PWD), never an argument or a file.
package db

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/scrub"
)

// Conn is how to reach a database.
type Conn struct {
	Engine   string // postgresql | mysql
	Host     string
	Port     int
	User     string
	Password string
	Database string
	SSLMode  string // postgres: require, disable, …
}

// Meta is db/<name>.meta.json.
type Meta struct {
	Version       int                  `json:"version"`
	Engine        string               `json:"engine"`
	ServerVersion string               `json:"server_version"`
	Extensions    []contract.Extension `json:"extensions"`
	Encoding      string               `json:"encoding"`
	Collation     string               `json:"collation"`
	Schemas       []string             `json:"schemas"`
	Bytes         int64                `json:"bytes"`
	Roles         []Role               `json:"roles"`
	Rows          map[string]int64     `json:"rows"`
	Source        Source               `json:"source"`
	Tool          string               `json:"tool"`
	Format        string               `json:"format"`
	Warnings      []string             `json:"warnings,omitempty"`
}

// Role is an application role and its grants, never a password.
type Role struct {
	Name   string   `json:"name"`
	Grants []string `json:"grants"`
}

// Source says where the dump came from.
type Source struct {
	Method   string     `json:"method"` // native_export | dump
	BackupID *string    `json:"backup_id"`
	BackupAt *time.Time `json:"backup_at"`
}

// PGEnv returns libpq's environment for a connection.
func PGEnv(c Conn) []string {
	port := c.Port
	if port == 0 {
		port = 5432
	}
	ssl := c.SSLMode
	if ssl == "" {
		ssl = "require"
	}
	scrub.Default.Add(c.Password)
	return []string{
		"PGHOST=" + c.Host, "PGPORT=" + strconv.Itoa(port), "PGUSER=" + c.User,
		"PGPASSWORD=" + c.Password, "PGDATABASE=" + c.Database, "PGSSLMODE=" + ssl,
		"PGCONNECT_TIMEOUT=30", "PGAPPNAME=brewless-backup",
	}
}

// MySQLEnv returns the client's environment for a connection.
func MySQLEnv(c Conn) []string {
	scrub.Default.Add(c.Password)
	return []string{"MYSQL_PWD=" + c.Password}
}

// MySQLArgs are the connection arguments (no password).
func MySQLArgs(c Conn) []string {
	port := c.Port
	if port == 0 {
		port = 3306
	}
	return []string{"--host=" + c.Host, "--port=" + strconv.Itoa(port), "--user=" + c.User}
}

// Format of a direct PostgreSQL dump. Plain is the provisional choice in
// ADR 0020; custom without compression is kept for the T6 measurement.
const (
	FormatPlain       = "plain"
	FormatCustomNoZip = "custom-z0"
)

// PGDumpCommand is the command restic runs for a direct dump. The
// connection comes from PGEnv.
func PGDumpCommand(format string) []string {
	cmd := []string{"pg_dump", "--no-password", "--quote-all-identifiers"}
	if format == FormatCustomNoZip {
		return append(cmd, "-Fc", "-Z0")
	}
	return append(cmd, "-Fp")
}

// MariaDBDumpCommand is the command restic runs for mariadb-dump.
func MariaDBDumpCommand(c Conn) []string {
	cmd := []string{"mariadb-dump", "--single-transaction", "--routines", "--triggers", "--events",
		"--hex-blob", "--default-character-set=utf8mb4", "--skip-dump-date"}
	cmd = append(cmd, MySQLArgs(c)...)
	// The database name as a plain argument: the dump then holds no
	// CREATE DATABASE/USE, so it restores into any (new) database.
	return append(cmd, "--", c.Database)
}

func run(ctx context.Context, env []string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(baseEnv(), env...)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s: %w: %s", name, err, scrub.Default.String(strings.TrimSpace(errb.String())))
	}
	return out.String(), nil
}

func baseEnv() []string {
	keep := []string{"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL", "SSL_CERT_FILE", "SSL_CERT_DIR", "TZ"}
	var out []string
	for _, k := range keep {
		if v, ok := os.LookupEnv(k); ok {
			out = append(out, k+"="+v)
		}
	}
	return out
}

// psql runs one query and returns rows of tab-separated fields.
func psql(ctx context.Context, c Conn, query string) ([][]string, error) {
	out, err := run(ctx, PGEnv(c), "psql", "--no-psqlrc", "-X", "-At", "-F", "\t", "-v", "ON_ERROR_STOP=1", "-c", query)
	if err != nil {
		return nil, err
	}
	var rows [][]string
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		rows = append(rows, strings.Split(line, "\t"))
	}
	return rows, nil
}

// PGMeta reads the meta of a live PostgreSQL database (direct dump).
func PGMeta(ctx context.Context, c Conn) (*Meta, error) {
	m := &Meta{Version: 1, Engine: "postgresql", Rows: map[string]int64{}, Extensions: []contract.Extension{}, Roles: []Role{}, Schemas: []string{}}
	rows, err := psql(ctx, c, `select current_setting('server_version'), pg_encoding_to_char(d.encoding), d.datcollate, pg_database_size(d.datname) from pg_database d where d.datname = current_database()`)
	if err != nil {
		return nil, err
	}
	if len(rows) == 1 && len(rows[0]) == 4 {
		m.ServerVersion = strings.Fields(rows[0][0])[0]
		m.Encoding = rows[0][1]
		m.Collation = rows[0][2]
		m.Bytes, _ = strconv.ParseInt(rows[0][3], 10, 64)
	}
	if rows, err = psql(ctx, c, `select extname, extversion from pg_extension order by extname`); err != nil {
		return nil, err
	}
	for _, r := range rows {
		v := r[1]
		m.Extensions = append(m.Extensions, contract.Extension{Name: r[0], Version: &v})
	}
	if rows, err = psql(ctx, c, `select nspname from pg_namespace where nspname not like 'pg\_%' and nspname <> 'information_schema' order by 1`); err != nil {
		return nil, err
	}
	for _, r := range rows {
		m.Schemas = append(m.Schemas, r[0])
	}
	// Application roles: those with a privilege on this database, without
	// system roles. Names and grants only.
	if rows, err = psql(ctx, c, `select r.rolname,
  concat_ws(',', case when has_database_privilege(r.oid, current_database(), 'CONNECT') then 'CONNECT' end,
                 case when has_database_privilege(r.oid, current_database(), 'CREATE') then 'CREATE' end,
                 case when has_database_privilege(r.oid, current_database(), 'TEMPORARY') then 'TEMPORARY' end,
                 case when r.rolcanlogin then 'LOGIN' end)
from pg_roles r where r.rolname !~ '^pg_' and r.rolname not in ('postgres','_rdsadmin','rdsadmin') and r.rolname <> current_user
  and (has_database_privilege(r.oid, current_database(), 'CONNECT') and r.rolcanlogin
       or exists (select 1 from pg_class c where c.relowner = r.oid))
order by 1`); err != nil {
		return nil, err
	}
	for _, r := range rows {
		role := Role{Name: r[0], Grants: []string{}}
		if len(r) > 1 && r[1] != "" {
			role.Grants = strings.Split(r[1], ",")
		}
		m.Roles = append(m.Roles, role)
	}
	if rows, err = psql(ctx, c, `select n.nspname || '.' || c.relname, greatest(c.reltuples, 0)::bigint from pg_class c join pg_namespace n on n.oid = c.relnamespace where c.relkind in ('r','p') and n.nspname not like 'pg\_%' and n.nspname <> 'information_schema' order by 1`); err != nil {
		return nil, err
	}
	for _, r := range rows {
		n, _ := strconv.ParseInt(r[1], 10, 64)
		m.Rows[r[0]] = n
	}
	m.Source = Source{Method: "dump"}
	m.Format = FormatPlain
	if v, err := ToolVersion(ctx, "pg_dump"); err == nil {
		m.Tool = "pg_dump " + v
	}
	return m, nil
}

// MySQLMeta reads the meta of a live MySQL/MariaDB database.
func MySQLMeta(ctx context.Context, c Conn) (*Meta, error) {
	m := &Meta{Version: 1, Engine: "mysql", Rows: map[string]int64{}, Extensions: []contract.Extension{}, Roles: []Role{}, Schemas: []string{c.Database}}
	q := func(query string) ([][]string, error) {
		args := append(MySQLArgs(c), "-N", "-B", "-e", query, c.Database)
		out, err := run(ctx, MySQLEnv(c), "mariadb", args...)
		if err != nil {
			return nil, err
		}
		var rows [][]string
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if line != "" {
				rows = append(rows, strings.Split(line, "\t"))
			}
		}
		return rows, nil
	}
	rows, err := q(`select version(), @@character_set_database, @@collation_database`)
	if err != nil {
		return nil, err
	}
	if len(rows) == 1 && len(rows[0]) == 3 {
		m.ServerVersion, m.Encoding, m.Collation = rows[0][0], rows[0][1], rows[0][2]
	}
	if rows, err = q(`select table_name, coalesce(table_rows,0), coalesce(data_length+index_length,0) from information_schema.tables where table_schema = database() and table_type = 'BASE TABLE' order by 1`); err != nil {
		return nil, err
	}
	for _, r := range rows {
		n, _ := strconv.ParseInt(r[1], 10, 64)
		b, _ := strconv.ParseInt(r[2], 10, 64)
		m.Rows[c.Database+"."+r[0]] = n
		m.Bytes += b
	}
	// Grants that name this schema, by user; no passwords.
	if rows, err = q(`select grantee, group_concat(distinct privilege_type order by privilege_type) from information_schema.schema_privileges where table_schema = database() group by grantee order by 1`); err == nil {
		for _, r := range rows {
			name := strings.Trim(strings.SplitN(r[0], "@", 2)[0], "'")
			m.Roles = append(m.Roles, Role{Name: name, Grants: strings.Split(r[1], ",")})
		}
	}
	m.Source = Source{Method: "dump"}
	m.Format = FormatPlain
	if v, err := ToolVersion(ctx, "mariadb-dump"); err == nil {
		m.Tool = "mariadb-dump " + v
	}
	return m, nil
}

var versionRe = regexp.MustCompile(`(\d+\.\d+(?:\.\d+)?)`)

// ToolVersion returns the version a client tool prints.
func ToolVersion(ctx context.Context, name string) (string, error) {
	out, err := exec.CommandContext(ctx, name, "--version").Output()
	if err != nil {
		return "", err
	}
	if m := versionRe.FindString(string(out)); m != "" {
		// mariadb-dump prints "from 11.4.2-MariaDB"; prefer that.
		if i := strings.Index(string(out), "from "); i >= 0 {
			if v := versionRe.FindString(string(out)[i:]); v != "" {
				return v, nil
			}
		}
		return m, nil
	}
	return strings.TrimSpace(string(out)), nil
}

// MetaFromTOC builds the meta of a native export from `pg_restore -l`.
// The archive does not hold extension versions or row counts; those stay
// empty and the meta says so in warnings.
func MetaFromTOC(toc string) *Meta {
	m := &Meta{Version: 1, Engine: "postgresql", Rows: map[string]int64{}, Extensions: []contract.Extension{}, Roles: []Role{}, Schemas: []string{}}
	schemas := map[string]bool{}
	roles := map[string]map[string]bool{}
	sc := bufio.NewScanner(strings.NewReader(toc))
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, ";") {
			l := strings.TrimSpace(strings.TrimPrefix(line, ";"))
			if v, ok := strings.CutPrefix(l, "Dumped from database version:"); ok {
				m.ServerVersion = strings.Fields(strings.TrimSpace(v))[0]
			}
			if v, ok := strings.CutPrefix(l, "Dumped by pg_dump version:"); ok {
				m.Tool = "pg_dump " + strings.TrimSpace(v)
			}
			if v, ok := strings.CutPrefix(l, "Encoding:"); ok {
				m.Encoding = strings.TrimSpace(v)
			}
			continue
		}
		// "<id>; <oid> <oid> <TYPE> <schema> <name> <owner>"
		_, rest, ok := strings.Cut(line, ";")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 3 {
			continue
		}
		f = f[2:]
		switch {
		case len(f) >= 3 && f[0] == "EXTENSION":
			m.Extensions = append(m.Extensions, contract.Extension{Name: f[2]})
		case len(f) >= 3 && f[0] == "SCHEMA":
			schemas[f[2]] = true
		case len(f) >= 4 && f[0] == "TABLE" && f[1] != "DATA":
			schemas[f[1]] = true
			m.Rows[f[1]+"."+f[2]] = -1
			owner := f[len(f)-1]
			if owner != "-" && owner != "postgres" {
				if roles[owner] == nil {
					roles[owner] = map[string]bool{}
				}
				roles[owner]["OWNER"] = true
			}
		case len(f) >= 3 && f[0] == "ACL":
			owner := f[len(f)-1]
			if owner != "-" && owner != "postgres" {
				if roles[owner] == nil {
					roles[owner] = map[string]bool{}
				}
			}
		}
	}
	for s := range schemas {
		m.Schemas = append(m.Schemas, s)
	}
	sort.Strings(m.Schemas)
	for name, g := range roles {
		r := Role{Name: name, Grants: []string{}}
		for k := range g {
			r.Grants = append(r.Grants, k)
		}
		sort.Strings(r.Grants)
		m.Roles = append(m.Roles, r)
	}
	sort.Slice(m.Roles, func(i, j int) bool { return m.Roles[i].Name < m.Roles[j].Name })
	m.Warnings = append(m.Warnings, "native export: extension versions and row counts are not in the archive (rows are -1)")
	m.Format = FormatPlain
	m.Source = Source{Method: "native_export"}
	return m
}

// JSON encodes the meta.
func (m *Meta) JSON() []byte {
	b, _ := json.MarshalIndent(m, "", "  ")
	return b
}

// ErrNoCredentials is returned when a database needs a secret that is not mounted.
var ErrNoCredentials = errors.New("database credentials are not mounted")
