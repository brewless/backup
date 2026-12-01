// Package logx writes JSON lines to stdout through the scrubber.
package logx

import (
	"io"
	"log/slog"
	"os"
	"sync"

	"github.com/brewless/backup/internal/scrub"
)

var (
	mu     sync.Mutex
	out    io.Writer = os.Stdout
	logger           = build(os.Stdout, slog.LevelInfo)
)

func build(w io.Writer, level slog.Level) *slog.Logger {
	sw := scrub.Default.Writer(w)
	return slog.New(slog.NewJSONHandler(sw, &slog.HandlerOptions{Level: level}))
}

// SetOutput sends the log to w (tests).
func SetOutput(w io.Writer, debug bool) {
	mu.Lock()
	defer mu.Unlock()
	out = w
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}
	logger = build(w, level)
}

// L returns the logger.
func L() *slog.Logger {
	mu.Lock()
	defer mu.Unlock()
	return logger
}

// Output returns the writer the log goes to, unscrubbed; use Tool for
// anything that writes into it.
func Output() io.Writer {
	mu.Lock()
	defer mu.Unlock()
	return out
}

// Tool returns a writer for a tool's stderr: every line becomes a log
// record with the tool's name, after scrubbing.
func Tool(name string) io.WriteCloser {
	return &toolWriter{name: name}
}

type toolWriter struct {
	name string
	buf  []byte
}

func (t *toolWriter) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	for {
		i := indexNL(t.buf)
		if i < 0 {
			break
		}
		line := string(t.buf[:i])
		t.buf = t.buf[i+1:]
		if line != "" {
			L().Info(scrub.Default.String(line), "tool", t.name)
		}
	}
	if len(t.buf) > 16*1024 {
		L().Info(scrub.Default.String(string(t.buf)), "tool", t.name)
		t.buf = t.buf[:0]
	}
	return len(p), nil
}

func (t *toolWriter) Close() error {
	if len(t.buf) > 0 {
		L().Info(scrub.Default.String(string(t.buf)), "tool", t.name)
		t.buf = nil
	}
	return nil
}

func indexNL(b []byte) int {
	for i, c := range b {
		if c == '\n' || c == '\r' {
			return i
		}
	}
	return -1
}
