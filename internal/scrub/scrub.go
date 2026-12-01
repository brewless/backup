// Package scrub removes secrets from text before it leaves the runner
// (threat model T-K1). Every log line, every captured stderr line of a tool
// and every error message in a report passes through a Scrubber.
//
// It removes two kinds of things:
//   - values the runner knows are secret (registered with Add): the runner
//     key, the recovery key, S3 and API secret keys, the webhook secret,
//     database passwords and every value of the dotenv;
//   - things that look like secrets whatever their value: key=value pairs
//     with a secret-sounding name, DSNs with a password, presigned query
//     strings, dotenv lines, PEM blocks, Authorization headers and long
//     base64 strings.
package scrub

import (
	"bytes"
	"io"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Mask replaces a removed value.
const Mask = "[redacted]"

// Scrubber is safe for concurrent use.
type Scrubber struct {
	mu     sync.RWMutex
	values []string
}

// New returns a scrubber that knows no values yet.
func New() *Scrubber { return &Scrubber{} }

// Default is the process-wide scrubber the logger uses.
var Default = New()

// Add registers secret values. Values shorter than 6 characters are ignored,
// because removing them would mangle ordinary text; patterns still apply.
func (s *Scrubber) Add(values ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range values {
		v = strings.TrimSpace(v)
		if len(v) < 6 {
			continue
		}
		dup := false
		for _, have := range s.values {
			if have == v {
				dup = true
				break
			}
		}
		if !dup {
			s.values = append(s.values, v)
		}
	}
	// Longest first, so a value that contains another is removed whole.
	sort.Slice(s.values, func(i, j int) bool { return len(s.values[i]) > len(s.values[j]) })
}

var patterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	// PEM blocks (private keys, certificates with keys).
	{regexp.MustCompile(`-----BEGIN [A-Z ]+-----[\s\S]*?-----END [A-Z ]+-----`), Mask},
	// A DSN or URL with a password: scheme://user:password@host
	{regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^:/@\s"']+):[^@\s"']+@`), `${1}:` + Mask + `@`},
	// Presigned or signed query strings: drop the whole query.
	{regexp.MustCompile(`(https?://[^\s?"']+)\?[^\s"']*(?i:x-amz-|signature=|sig=|token=|expires=)[^\s"']*`), `${1}?` + Mask},
	// Authorization and auth headers.
	{regexp.MustCompile(`(?i)\b(authorization)(["']?\s*[:=]\s*["']?)[^\n"']+`), `${1}${2}` + Mask},
	{regexp.MustCompile(`(?i)\b(x-auth-token|x-amz-security-token|x-brewless-signature)(["']?\s*[:=]\s*["']?)[^\s"',}]+`), `${1}${2}` + Mask},
	{regexp.MustCompile(`(?i)\b(Signature=)[0-9a-f]{6,}`), `${1}` + Mask},
	// key=value or "key": "value" with a secret-sounding name.
	{regexp.MustCompile(`(?i)([a-z0-9_.-]*(?:password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|credential)[a-z0-9_.-]*)(["']?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,}&]+)`), `${1}${2}` + Mask},
	// dotenv lines: KEY=value at the start of a line.
	{regexp.MustCompile(`(?m)^(\s*(?:export\s+)?[A-Z][A-Z0-9_]*=)(.+)$`), `${1}` + Mask},
	// Scaleway access keys.
	{regexp.MustCompile(`\bSCW[A-Z0-9]{17}\b`), Mask},
}

// Long base64 or base64url strings with mixed case and a digit, as random
// keys are. Hex ids (restic snapshot and key ids) are lower case only and are
// left alone, so reports and logs keep their ids.
var b64 = regexp.MustCompile(`[A-Za-z0-9+/_-]{32,}={0,2}`)

func looksRandom(s string) bool {
	var upper, lower, digit bool
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			upper = true
		case r >= 'a' && r <= 'z':
			lower = true
		case r >= '0' && r <= '9':
			digit = true
		}
	}
	return upper && lower && digit
}

// pathLike tells a file path or URL path from a base64 key: it starts with
// "/", or has a segment that is a plain lower-case word (tmp, buckets, …).
// Keys the runner knows are registered with Add and removed regardless.
func pathLike(s string) bool {
	if !strings.Contains(s, "/") {
		return false
	}
	if strings.HasPrefix(s, "/") {
		return true
	}
	for _, seg := range strings.Split(s, "/") {
		if len(seg) >= 3 && strings.ToLower(seg) == seg && strings.Trim(seg, "abcdefghijklmnopqrstuvwxyz-_.") == "" {
			return true
		}
	}
	return false
}

// String returns s without secrets.
func (s *Scrubber) String(in string) string {
	s.mu.RLock()
	values := s.values
	s.mu.RUnlock()
	out := in
	for _, v := range values {
		if strings.Contains(out, v) {
			out = strings.ReplaceAll(out, v, Mask)
		}
	}
	for _, p := range patterns {
		out = p.re.ReplaceAllString(out, p.repl)
	}
	out = b64.ReplaceAllStringFunc(out, func(m string) string {
		if looksRandom(m) && !pathLike(m) {
			return Mask
		}
		return m
	})
	return out
}

// Writer returns a writer that scrubs whole lines before passing them on.
// Call Close (or Flush) to write a last line without a newline.
func (s *Scrubber) Writer(w io.Writer) *LineWriter {
	return &LineWriter{s: s, w: w}
}

// LineWriter scrubs line by line.
type LineWriter struct {
	s   *Scrubber
	w   io.Writer
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *LineWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf.Write(p)
	for {
		i := bytes.IndexByte(l.buf.Bytes(), '\n')
		if i < 0 {
			break
		}
		line := l.buf.Next(i + 1)
		if _, err := io.WriteString(l.w, l.s.String(string(line))); err != nil {
			return len(p), err
		}
	}
	// A line without an end that grows too long is flushed anyway.
	if l.buf.Len() > 64*1024 {
		_, err := io.WriteString(l.w, l.s.String(l.buf.String()))
		l.buf.Reset()
		return len(p), err
	}
	return len(p), nil
}

// Close writes what is left.
func (l *LineWriter) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buf.Len() == 0 {
		return nil
	}
	_, err := io.WriteString(l.w, l.s.String(l.buf.String()))
	l.buf.Reset()
	return err
}
