package rclone

import (
	"strings"
	"testing"
)

// Only a refusal by the kernel gets the explanation; it always names euid,
// CAP_SYS_ADMIN and /dev/fuse.
func TestNotPermitted(t *testing.T) {
	if notPermitted("Fatal error: failed to mount FUSE fs: no such file") != "" {
		t.Fatal("another failure was explained as a refusal")
	}
	why := notPermitted("mount helper error: fusermount3: mount failed: Operation not permitted")
	if !strings.Contains(why, "the kernel refused the FUSE mount") || !strings.Contains(why, "euid ") || !strings.Contains(why, "CAP_SYS_ADMIN ") || !strings.Contains(why, "/dev/fuse ") {
		t.Fatalf("why: %s", why)
	}
}
