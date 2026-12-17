package db

import (
	"bufio"
	"bytes"
	"io"
	"regexp"
)

// SessionLocalWriter rewrites a plain pg_dump for `psql --single-transaction`
// as `brewless db:import` does (contract, "The restore target"): every
// session `SET name = …` outside COPY data becomes `SET LOCAL`, and
// `set_config(…, false)` becomes `set_config(…, true)`, so nothing outlives
// the restore's transaction. Serverless SQL pools sessions, and a dump's
// empty search_path would otherwise reach other connections.
// `SET transaction_timeout` is left out: PostgreSQL 15 and 16 do not know it.
//
// Ownership and privileges are left out as well, as `pg_restore --no-owner
// --no-privileges` would: the restore loads as the target's own user, which
// then owns what it makes, and the source's roles need not exist there. So
// are the statements on schema public that only its owner may run (`CREATE`,
// `COMMENT ON`): on PostgreSQL 15+ a new database's public belongs to the
// database owner, not to the user that loads (a rebuild into a Managed
// Database, 17 December 2026).
//
// Lines are handled one at a time; Flush (or Close) writes a last line that
// has no newline.
type SessionLocalWriter struct {
	w    *bufio.Writer
	line []byte
	copy bool
}

func NewSessionLocalWriter(w io.Writer) *SessionLocalWriter {
	return &SessionLocalWriter{w: bufio.NewWriterSize(w, 256<<10)}
}

var (
	setRe       = regexp.MustCompile(`^SET [A-Za-z_.]+ = `)
	setConfigRe = regexp.MustCompile(`^SELECT pg_catalog\.set_config\(.*, false\);$`)
	copyRe      = regexp.MustCompile(`^COPY .* FROM stdin;$`)
	skipRe      = regexp.MustCompile(`^(?:ALTER [A-Z ]+ .* OWNER TO .*|GRANT .*|REVOKE .*|ALTER DEFAULT PRIVILEGES .*|COMMENT ON SCHEMA "?public"? IS .*|CREATE SCHEMA "?public"?);$`)
)

func (s *SessionLocalWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			s.line = append(s.line, p...)
			break
		}
		s.line = append(s.line, p[:i]...)
		p = p[i+1:]
		if err := s.emit(s.line, true); err != nil {
			return 0, err
		}
		s.line = s.line[:0]
	}
	return n, nil
}

func (s *SessionLocalWriter) emit(line []byte, nl bool) error {
	out := line
	switch {
	case s.copy:
		if string(line) == `\.` {
			s.copy = false
		}
	case copyRe.Match(line):
		s.copy = true
	case bytes.HasPrefix(line, []byte("SET transaction_timeout = ")), skipRe.Match(line):
		return nil
	case setRe.Match(line):
		out = append([]byte("SET LOCAL "), line[len("SET "):]...)
	case setConfigRe.Match(line):
		out = append(append([]byte{}, line[:len(line)-len("false);")]...), "true);"...)
	}
	if _, err := s.w.Write(out); err != nil {
		return err
	}
	if nl {
		return s.w.WriteByte('\n')
	}
	return nil
}

// Flush writes a pending last line and the buffer.
func (s *SessionLocalWriter) Flush() error {
	if len(s.line) > 0 {
		if err := s.emit(s.line, false); err != nil {
			return err
		}
		s.line = s.line[:0]
	}
	return s.w.Flush()
}
