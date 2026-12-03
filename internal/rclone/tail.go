package rclone

import (
	"encoding/json"
	"strings"
	"sync"

	"github.com/brewless/backup/internal/scrub"
)

// tailLines is how many of rclone's last output lines a failed mount
// carries in its error.
const tailLines = 5

// tail keeps the last lines rclone wrote, so a mount that exits can say
// why (pilot, 3 December 2026: "rclone mount exited: exit status 1" and
// nothing else). Lines are scrubbed when read.
type tail struct {
	mu    sync.Mutex
	buf   []byte
	lines []string
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	for {
		i := strings.IndexByte(string(t.buf), '\n')
		if i < 0 {
			break
		}
		t.add(string(t.buf[:i]))
		t.buf = t.buf[i+1:]
	}
	if len(t.buf) > 16*1024 {
		t.add(string(t.buf))
		t.buf = t.buf[:0]
	}
	return len(p), nil
}

func (t *tail) add(line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	// With --use-json-log each line is {"level","msg",...}; the message is
	// what tells the cause.
	var j struct {
		Msg string `json:"msg"`
	}
	if strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &j) == nil && j.Msg != "" {
		line = j.Msg
	}
	t.lines = append(t.lines, line)
	if len(t.lines) > tailLines {
		t.lines = t.lines[len(t.lines)-tailLines:]
	}
}

// String is the last lines, scrubbed, joined with " | ".
func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	lines := append([]string{}, t.lines...)
	if rest := strings.TrimSpace(string(t.buf)); rest != "" {
		lines = append(lines, rest)
	}
	return scrub.Default.String(strings.Join(lines, " | "))
}
