package rclone

import (
	"strings"
	"testing"

	"github.com/brewless/backup/internal/scrub"
)

// A mount that fails says why: rclone's last lines, the JSON log's
// message only, scrubbed, at most tailLines of them.
func TestTailOfAFailedMount(t *testing.T) {
	scrub.Default.Add("SCWSECRETKEY0123456789")
	var tl tail
	for i := 0; i < 8; i++ {
		tl.Write([]byte(`{"level":"notice","msg":"line ` + string(rune('0'+i)) + `"}` + "\n"))
	}
	tl.Write([]byte(`{"level":"critical","msg":"Fatal error: failed to mount FUSE fs: fusermount3: mount failed: Operation not permitted (key SCWSECRETKEY0123456789)"}` + "\n"))
	tl.Write([]byte("partial line without newline"))
	got := tl.String()
	if strings.Contains(got, "SCWSECRETKEY0123456789") {
		t.Fatalf("a secret reached the error: %s", got)
	}
	if !strings.Contains(got, "Operation not permitted") || !strings.Contains(got, "partial line without newline") || strings.Contains(got, `"level"`) {
		t.Fatalf("tail: %s", got)
	}
	if n := strings.Count(got, " | ") + 1; n != tailLines+1 || strings.Contains(got, "line 3") {
		t.Fatalf("%d lines kept: %s", n, got)
	}
}
