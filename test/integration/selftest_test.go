//go:build integration

package integration

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// `selftest --offline` mounts a local directory through FUSE as the user
// it runs as and reads a file back (pilot, 3 December 2026: the bucket
// mount failed as the image's non-root user where a probe as root passed).
// As root it passes and says so; as another user it either passes too or
// names the uid and rclone's own reason.
func TestSelfTestMountsAsItsUser(t *testing.T) {
	run := func(uid int) (int, string) {
		t.Helper()
		dir, err := os.MkdirTemp("", "bbit-selftest")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		os.Chmod(dir, 0o755)
		bin := filepath.Join(dir, "brewless-backup")
		copyFile(t, binary(t), bin)
		work := filepath.Join(dir, "work")
		os.Mkdir(work, 0o777)
		os.Chmod(work, 0o777)
		cmd := exec.Command(bin, "selftest", "--offline", "--work-dir", work)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + work, "TMPDIR=" + work}
		if uid != os.Getuid() {
			cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(uid)}}
		}
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err = cmd.Run()
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode(), out.String()
		} else if err != nil {
			t.Fatal(err)
		}
		return 0, out.String()
	}

	code, out := run(os.Getuid())
	if code != 0 || !strings.Contains(out, `"fuse_mount":"ok"`) {
		t.Fatalf("selftest as uid %d: exit %d\n%s", os.Getuid(), code, out)
	}
	if os.Getuid() != 0 {
		return
	}
	code, out = run(65534)
	switch {
	case code == 0 && strings.Contains(out, `"fuse_mount":"ok"`):
		t.Log("FUSE mounts as uid 65534 here too")
	case code != 0 && strings.Contains(out, "FUSE mount as uid 65534: rclone mount exited: exit status 1: "):
		t.Logf("as uid 65534 the selftest names the cause:\n%s", out)
	default:
		t.Fatalf("selftest as uid 65534: exit %d, no FUSE verdict\n%s", code, out)
	}
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	in, err := os.Open(from)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	out.Close()
}
