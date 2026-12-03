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
// it runs as, reads a file back and says what the mount depends on: euid,
// CAP_SYS_ADMIN and /dev/fuse. As root it passes; as root without
// CAP_SYS_ADMIN it fails with the pilot's error and names the missing
// capability; as another user it either passes or names rclone's reason.
func TestSelfTestMountsAsItsUser(t *testing.T) {
	run := func(uid int, wrap ...string) (int, string) {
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
		argv := append(append([]string{}, wrap...), bin, "selftest", "--offline", "--work-dir", work)
		cmd := exec.Command(argv[0], argv[1:]...)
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
	if code != 0 || !strings.Contains(out, `"fuse_mount":"ok"`) || !strings.Contains(out, "CAP_SYS_ADMIN yes, /dev/fuse writable") {
		t.Fatalf("selftest as uid %d: exit %d\n%s", os.Getuid(), code, out)
	}
	if os.Getuid() != 0 {
		return
	}
	// The pilot's failure (v0.4.0, 3 December 2026): root, but without
	// CAP_SYS_ADMIN. rclone goes through fusermount3 as uid 0 too, and the
	// kernel refuses the mount; the selftest says which it is.
	if _, err := exec.LookPath("setpriv"); err == nil {
		code, out = run(0, "setpriv", "--inh-caps=-sys_admin", "--bounding-set=-sys_admin", "--")
		if code == 0 || !strings.Contains(out, "this container has no CAP_SYS_ADMIN (euid 0, CAP_SYS_ADMIN no") || !strings.Contains(out, "fusermount3: mount failed: Operation not permitted") {
			t.Fatalf("selftest as root without CAP_SYS_ADMIN: exit %d\n%s", code, out)
		}
	} else {
		t.Log("no setpriv here: the case without CAP_SYS_ADMIN is not run")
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
