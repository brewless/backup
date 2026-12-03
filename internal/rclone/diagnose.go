package rclone

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// capSysAdmin is CAP_SYS_ADMIN's bit in /proc/self/status CapEff.
const capSysAdmin = 21

// FUSEContext says what a FUSE mount depends on in this process: the
// effective uid, whether CAP_SYS_ADMIN is effective, and whether /dev/fuse
// can be opened for writing. rclone mounts through fusermount3 also as
// uid 0, and fusermount3 fails with "Operation not permitted" without
// CAP_SYS_ADMIN, as uid 0 too (measured 3 December 2026 with this image and
// rclone/rclone:1.76 under podman: the same three lines as on the pilot
// without the capability, a working mount with it).
func FUSEContext() string {
	return fmt.Sprintf("euid %d, CAP_SYS_ADMIN %s, /dev/fuse %s", os.Geteuid(), capState(), devFuseState())
}

func capState() string {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return "unknown"
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "CapEff:"); ok {
			n, err := strconv.ParseUint(strings.TrimSpace(v), 16, 64)
			if err != nil {
				return "unknown"
			}
			if n&(1<<capSysAdmin) != 0 {
				return "yes"
			}
			return "no"
		}
	}
	return "unknown"
}

func devFuseState() string {
	if _, err := os.Stat("/dev/fuse"); err != nil {
		return "missing"
	}
	if err := syscall.Access("/dev/fuse", 2); err != nil { // W_OK
		return "not writable"
	}
	return "writable"
}

// notPermitted reports whether rclone's output says the kernel refused the
// mount, and explains it.
func notPermitted(out string) string {
	if !strings.Contains(out, "Operation not permitted") {
		return ""
	}
	ctx := FUSEContext()
	if capState() == "no" {
		return "the kernel refused the FUSE mount: this container has no CAP_SYS_ADMIN (" + ctx + ")"
	}
	return "the kernel refused the FUSE mount (" + ctx + ")"
}
