package db

import (
	"bytes"
	"io"
)

// headerLimit is how much of a dump's start is inspected: pg_dump writes
// its SET lines in the header only.
const headerLimit = 64 * 1024

// CompatWriter passes a plain SQL dump through to w, dropping the header
// settings a target older than the dumping pg_dump does not know.
// pg_dump 17+ writes `SET transaction_timeout = 0;`, which PostgreSQL 15
// and 16 refuse. Only the first 64 KiB are inspected; the rest is copied.
func CompatWriter(w io.Writer, targetMajor int) io.Writer {
	if targetMajor == 0 || targetMajor >= 17 {
		return w
	}
	return &compat{w: w, drop: [][]byte{[]byte("SET transaction_timeout")}}
}

type compat struct {
	w    io.Writer
	drop [][]byte
	seen int
	buf  []byte
}

func (c *compat) Write(p []byte) (int, error) {
	if c.seen >= headerLimit {
		return c.w.Write(p)
	}
	n := len(p)
	c.buf = append(c.buf, p...)
	for {
		i := bytes.IndexByte(c.buf, '\n')
		if i < 0 {
			break
		}
		line := c.buf[:i+1]
		c.seen += len(line)
		keep := true
		for _, d := range c.drop {
			if bytes.HasPrefix(line, d) {
				keep = false
			}
		}
		if keep {
			if _, err := c.w.Write(line); err != nil {
				return 0, err
			}
		}
		c.buf = c.buf[i+1:]
		if c.seen >= headerLimit {
			rest := c.buf
			c.buf = nil
			if _, err := c.w.Write(rest); err != nil {
				return 0, err
			}
			break
		}
	}
	return n, nil
}

// Flush writes a last line without a newline. Callers close their stream after it.
func Flush(w io.Writer) error {
	if c, ok := w.(*compat); ok && len(c.buf) > 0 {
		_, err := c.w.Write(c.buf)
		c.buf = nil
		return err
	}
	return nil
}
