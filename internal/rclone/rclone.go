// Package rclone runs the pinned rclone binary: remotes defined only through
// environment variables, and the read-only mount of a source bucket.
package rclone

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/brewless/backup/internal/logx"
)

// Bin is the rclone binary.
var Bin = "rclone"

// DirCacheTime is how long the mount keeps a directory listing. restic
// reads each directory once, so a long cache only costs memory. Measured
// at one million objects (T10): with 1h rclone passed 1.4 GB and was
// killed in a 4 GB VM; with 1m it peaked at 945 MB and the run took the
// same time. BL-388 §5.3 proposed 1h.
var DirCacheTime = "1m"

// Remote is an S3 remote defined in the environment (RCLONE_CONFIG_<NAME>_*),
// so its keys are never written to a config file.
type Remote struct {
	Name      string // upper case letters and digits
	Endpoint  string
	Region    string
	AccessKey string
	SecretKey string
	PathStyle bool
	Provider  string // "Scaleway", "Minio", "Other"
}

// Env returns the remote's variables.
func (r Remote) Env() []string {
	p := "RCLONE_CONFIG_" + strings.ToUpper(r.Name) + "_"
	provider := r.Provider
	if provider == "" {
		provider = "Other"
	}
	env := []string{
		p + "TYPE=s3",
		p + "PROVIDER=" + provider,
		p + "ENV_AUTH=false",
		p + "ACCESS_KEY_ID=" + r.AccessKey,
		p + "SECRET_ACCESS_KEY=" + r.SecretKey,
		p + "ENDPOINT=" + r.Endpoint,
		p + "REGION=" + r.Region,
		p + "NO_CHECK_BUCKET=true",
	}
	if r.PathStyle {
		env = append(env, p+"FORCE_PATH_STYLE=true")
	} else {
		env = append(env, p+"FORCE_PATH_STYLE=false")
	}
	return env
}

// Path returns "<name>:<bucket>/<prefix>".
func (r Remote) Path(bucket, prefix string) string {
	p := strings.ToLower(r.Name) + ":" + bucket
	if prefix = strings.Trim(prefix, "/"); prefix != "" {
		p += "/" + prefix
	}
	return p
}

func baseEnv() []string {
	keep := []string{"PATH", "HOME", "TMPDIR", "LANG", "SSL_CERT_FILE", "SSL_CERT_DIR", "TZ"}
	var out []string
	for _, k := range keep {
		if v, ok := os.LookupEnv(k); ok {
			out = append(out, k+"="+v)
		}
	}
	return out
}

// Mount is a running read-only mount.
type Mount struct {
	Dir  string
	cmd  *exec.Cmd
	log  interface{ Close() error }
	done chan struct{}
}

// ErrNoFUSE means the mount cannot work here (no /dev/fuse or no permission).
var ErrNoFUSE = errors.New("FUSE is not available: the bucket adapter needs /dev/fuse and CAP_SYS_ADMIN")

// FUSEAvailable reports whether a FUSE mount can be attempted.
func FUSEAvailable() error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("%w (not Linux)", ErrNoFUSE)
	}
	if _, err := os.Stat("/dev/fuse"); err != nil {
		return ErrNoFUSE
	}
	if _, err := exec.LookPath("fusermount3"); err != nil {
		if _, err2 := exec.LookPath("fusermount"); err2 != nil {
			return fmt.Errorf("%w (no fusermount)", ErrNoFUSE)
		}
	}
	return nil
}

// MountReadOnly mounts remote:bucket at dir, read-only, with S3's
// LastModified as mtime, and waits until it is up. filters are rclone
// filter flags (--exclude …).
func MountReadOnly(ctx context.Context, r Remote, bucket, dir string, filters []string) (*Mount, error) {
	args := []string{"--use-server-modtime", "--no-checksum", "--s3-no-head-object"}
	return mount(ctx, r.Path(bucket, ""), dir, append(baseEnv(), r.Env()...), append(args, filters...))
}

// ProbeMount mounts a local directory read-only through FUSE, as the user
// the runner runs as, and reads a file back: the bucket adapter's mount,
// without a bucket. The pilot's first bucket item failed where a probe as
// root had passed (3 December 2026), so the selftest tries the real thing.
func ProbeMount(ctx context.Context, workDir string) error {
	src, err := os.MkdirTemp(workDir, "fuse-probe-src")
	if err != nil {
		return err
	}
	defer os.RemoveAll(src)
	const want = "brewless-backup FUSE probe"
	if err := os.WriteFile(filepath.Join(src, "probe.txt"), []byte(want), 0o600); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(workDir, "fuse-probe-mnt")
	if err != nil {
		return err
	}
	defer os.Remove(dir)
	m, err := mount(ctx, src, dir, baseEnv(), nil)
	if err != nil {
		return err
	}
	defer m.Close()
	got, err := os.ReadFile(filepath.Join(dir, "probe.txt"))
	if err != nil {
		return fmt.Errorf("reading through the mount: %w", err)
	}
	if string(got) != want {
		return errors.New("reading through the mount gave other bytes")
	}
	return nil
}

func mount(ctx context.Context, source, dir string, env, extra []string) (*Mount, error) {
	if err := FUSEAvailable(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	args := []string{"mount", source, dir,
		"--read-only", "--vfs-cache-mode", "off",
		"--dir-cache-time", DirCacheTime, "--attr-timeout", DirCacheTime,
		"--log-level", "NOTICE", "--use-json-log"}
	args = append(args, extra...)
	cmd := exec.Command(Bin, args...)
	cmd.Env = env
	tw := logx.Tool("rclone")
	last := &tail{}
	cmd.Stderr = io.MultiWriter(tw, last)
	cmd.Stdout = tw
	before, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	m := &Mount{Dir: dir, cmd: cmd, log: tw, done: make(chan struct{})}
	exited := make(chan error, 1)
	go func() { err := cmd.Wait(); close(m.done); exited <- err }()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-exited:
			tw.Close()
			out := last.String()
			if why := notPermitted(out); why != "" {
				logx.L().Error("FUSE mount refused", "why", why)
				return nil, fmt.Errorf("rclone mount exited: %w: %s; %s", err, why, out)
			}
			if out != "" {
				return nil, fmt.Errorf("rclone mount exited: %w: %s", err, out)
			}
			return nil, fmt.Errorf("rclone mount exited: %w", err)
		case <-ctx.Done():
			m.Close()
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		if mounted(dir, before) {
			return m, nil
		}
	}
	m.Close()
	if out := last.String(); out != "" {
		return nil, fmt.Errorf("rclone mount did not come up within 60 s: %s", out)
	}
	return nil, errors.New("rclone mount did not come up within 60 s")
}

// CopyBucket copies remote:bucket into dir with rclone copy: every object
// a file, with S3's LastModified as its mtime (--use-server-modtime), as
// the mount shows it. filters are the same rclone filter flags as for the
// mount. dir should be empty: nothing is deleted there.
func CopyBucket(ctx context.Context, r Remote, bucket, dir string, filters []string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	args := []string{"copy", r.Path(bucket, ""), dir,
		"--use-server-modtime", "--s3-no-head-object", "--no-check-dest", "--no-traverse",
		"--transfers", "16", "--checkers", "16",
		"--log-level", "NOTICE", "--use-json-log"}
	args = append(args, filters...)
	cmd := exec.CommandContext(ctx, Bin, args...)
	cmd.Env = append(baseEnv(), r.Env()...)
	tw := logx.Tool("rclone")
	defer tw.Close()
	last := &tail{}
	cmd.Stderr = io.MultiWriter(tw, last)
	cmd.Stdout = tw
	if err := cmd.Run(); err != nil {
		if out := last.String(); out != "" {
			return fmt.Errorf("rclone copy: %w: %s", err, out)
		}
		return fmt.Errorf("rclone copy: %w", err)
	}
	return nil
}

func mounted(dir string, before os.FileInfo) bool {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) > 4 && f[4] == dir {
				return true
			}
		}
		return false
	}
	now, err := os.Stat(dir)
	return err == nil && !os.SameFile(before, now)
}

// Close unmounts.
func (m *Mount) Close() error {
	if m == nil || m.cmd == nil || m.cmd.Process == nil {
		return nil
	}
	for _, bin := range []string{"fusermount3", "fusermount"} {
		if _, err := exec.LookPath(bin); err == nil {
			_ = exec.Command(bin, "-u", "-z", m.Dir).Run()
			break
		}
	}
	_ = m.cmd.Process.Signal(os.Interrupt)
	select {
	case <-m.done:
	case <-time.After(10 * time.Second):
		_ = m.cmd.Process.Kill()
		<-m.done
	}
	if m.log != nil {
		_ = m.log.Close()
	}
	return nil
}

// Version returns rclone's version ("1.76.0").
func Version(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, Bin, "version").Output()
	if err != nil {
		return "", err
	}
	first := strings.SplitN(string(out), "\n", 2)[0]
	f := strings.Fields(first)
	if len(f) >= 2 {
		return strings.TrimPrefix(f[1], "v"), nil
	}
	return "", errors.New("unexpected rclone version output")
}
