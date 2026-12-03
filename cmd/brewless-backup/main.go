// Command brewless-backup is the Brewless backup runner and the offline
// recovery tool. See README.md and contract/contract.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/db"
	"github.com/brewless/backup/internal/exitcode"
	"github.com/brewless/backup/internal/logx"
	"github.com/brewless/backup/internal/rclone"
	"github.com/brewless/backup/internal/recovertool"
	"github.com/brewless/backup/internal/runner"
	"github.com/brewless/backup/internal/scrub"
	"github.com/brewless/backup/internal/version"
)

const usage = `brewless-backup %s: backups into your own buckets, with restic and rclone

Usage:
  brewless-backup backup [--trigger schedule|manual|cli|rollout]
  brewless-backup backup --source mount --run ID   on the temporary Instance: the mount buckets of the job's run ID
  brewless-backup maintain [--request ID]   (requests: pin, unpin, remove-key)
  brewless-backup run restore|dump|restore-test|test-destination|recovery-key|rotate-key|rotate --request ID
  brewless-backup run selftest
  brewless-backup recover --help        restore without Brewless
  brewless-backup selftest --offline    check the tools in this image
  brewless-backup version

Exit codes: 0 success, 2 partial, 3 failed, 4 refused, 5 configuration error.
The runner is configured with BB_* variables (contract/contract.md).
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) (code int) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	defer func() {
		if p := recover(); p != nil {
			// A panic's text may hold anything: it goes through the scrubber.
			logx.L().Error("panic", "error", scrub.Default.String(fmt.Sprint(p)), "stack", scrub.Default.String(string(debug.Stack())))
			code = exitcode.Failed
		}
	}()
	if len(args) == 0 {
		fmt.Fprintf(stderr, usage, version.Version)
		return exitcode.Config
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "brewless-backup %s (%s), layout %d\n", version.Version, version.Commit, version.Layout)
		return 0
	case "help", "--help", "-h":
		fmt.Fprintf(stdout, usage, version.Version)
		return 0
	case "internal-export":
		// Run by restic --stdin-from-command; its stdout is the SQL.
		if err := db.RunInternalExport(ctx); err != nil {
			fmt.Fprintln(stderr, scrub.Default.String(err.Error()))
			return 1
		}
		return 0
	case "recover":
		return recovertool.Main(ctx, rest, stdout, stderr)
	case "selftest":
		fs := flag.NewFlagSet("selftest", flag.ContinueOnError)
		offline := fs.Bool("offline", false, "")
		workDir := fs.String("work-dir", os.TempDir(), "")
		if err := fs.Parse(rest); err != nil {
			return exitcode.Config
		}
		if !*offline {
			fmt.Fprintln(stderr, "selftest without --offline runs as `run selftest`")
			return exitcode.Config
		}
		problems := runner.SelfTest(ctx, *workDir)
		for k, v := range runner.Tools(ctx) {
			logx.L().Info("tool", "name", k, "version", v)
		}
		if len(problems) > 0 {
			for _, p := range problems {
				logx.L().Error("selftest", "problem", p)
			}
			return exitcode.Failed
		}
		logx.L().Info("selftest passed", "runner", version.Version, "fuse_mount", "ok", "fuse", rclone.FUSEContext())
		return 0
	case "backup", "maintain", "run":
		return command(ctx, cmd, rest, stderr)
	}
	fmt.Fprintf(stderr, usage, version.Version)
	return exitcode.Config
}

func command(ctx context.Context, cmd string, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	trigger := fs.String("trigger", "schedule", "")
	request := fs.String("request", "", "")
	workDir := fs.String("work-dir", "", "")
	source := fs.String("source", contract.SourceCopy, "")
	pointRun := fs.String("run", "", "")
	sub := ""
	if cmd == "run" {
		if len(args) == 0 {
			fmt.Fprintln(stderr, "run needs a subcommand")
			return exitcode.Config
		}
		sub, args = args[0], args[1:]
		if *trigger == "schedule" {
			*trigger = "manual"
		}
	}
	if err := fs.Parse(args); err != nil {
		return exitcode.Config
	}
	if cmd == "run" && *trigger == "schedule" {
		*trigger = "manual"
	}
	switch *trigger {
	case "schedule", "manual", "cli", "rollout":
	default:
		fmt.Fprintln(stderr, "--trigger must be schedule, manual, cli or rollout")
		return exitcode.Config
	}
	kinds := map[string]bool{contract.RequestRestore: true, contract.RequestDump: true, contract.RequestTestDestination: true, contract.RequestRecoveryKey: true, contract.RequestRestoreTest: true, contract.RequestRotateKey: true, contract.RequestRotate: true, "selftest": true}
	if cmd == "run" && contract.MaintainRequests[sub] {
		// It deletes or replaces repository files: only the prune identity may.
		fmt.Fprintf(stderr, "%s runs as `maintain --request ID`, not under run\n", sub)
		return exitcode.Config
	}
	if cmd == "run" && !kinds[sub] {
		fmt.Fprintf(stderr, "unknown run subcommand %q\n", sub)
		return exitcode.Config
	}
	if cmd == "backup" && *request != "" {
		fmt.Fprintln(stderr, "backup takes no --request")
		return exitcode.Config
	}
	// The job copies (--source copy); the temporary Instance mounts the
	// plan's mount buckets for the job's run (--source mount --run ID).
	if *source != contract.SourceCopy && *source != contract.SourceMount {
		fmt.Fprintln(stderr, "--source must be copy or mount")
		return exitcode.Config
	}
	if cmd != "backup" && (*source != contract.SourceCopy || *pointRun != "") {
		fmt.Fprintln(stderr, "--source and --run belong to backup")
		return exitcode.Config
	}
	if (*source == contract.SourceMount) != (*pointRun != "") || !validRunID(*pointRun) {
		fmt.Fprintln(stderr, "backup --source mount needs --run <run id of the job's backup>, and only it")
		return exitcode.Config
	}
	if cmd == "run" && sub != "selftest" && *request == "" {
		fmt.Fprintln(stderr, "run "+sub+" needs --request ID")
		return exitcode.Config
	}

	env, envErr := runner.LoadEnv(nil)
	if *workDir != "" {
		env.WorkDir = *workDir
	}
	r := runner.New(env, cmd, *trigger)
	if cmd == "backup" {
		r.Source = *source
		// Its own run id is JOB_RUN_ID, which the control plane sets to
		// <run id>-mount; --run only names the point its snapshots join.
		r.PointRun = *pointRun
	}
	if (cmd == "run" && sub != "selftest") || (cmd == "maintain" && *request != "") {
		r.RequestID = strings.ToLower(*request)
	}
	if envErr != nil {
		logx.L().Error("configuration error", "error", envErr.Error())
		r.FailEarly(ctx, contract.ErrConfig, envErr)
		return exitcode.Config
	}
	if err := os.MkdirAll(env.WorkDir, 0o700); err != nil {
		logx.L().Error("work directory", "error", err.Error())
		r.FailEarly(ctx, contract.ErrConfig, err)
		return exitcode.Config
	}
	if err := r.LoadPlan(ctx); err != nil {
		return refusedOrCode(ctx, r, err)
	}
	if err := r.Begin(ctx); err != nil {
		return refusedOrCode(ctx, r, err)
	}
	r.ReleaseLocks(ctx)
	switch cmd {
	case "backup":
		return r.Backup(ctx)
	case "maintain":
		if *request != "" {
			return r.RunRequest(ctx, "", strings.ToLower(*request))
		}
		return r.Maintain(ctx)
	}
	if sub == "selftest" {
		return r.RunSelfTest(ctx)
	}
	return r.RunRequest(ctx, sub, strings.ToLower(*request))
}

// validRunID keeps --run to a run id: letters, digits and dashes.
func validRunID(id string) bool {
	if len(id) > 100 {
		return false
	}
	for _, c := range id {
		ok := c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if !ok {
			return false
		}
	}
	return true
}

func refusedOrCode(ctx context.Context, r *runner.Runner, err error) int {
	var ref *runner.Refused
	if errors.As(err, &ref) {
		return r.ReportRefused(ctx, ref)
	}
	var ec *exitcode.Error
	code := exitcode.Failed
	if errors.As(err, &ec) {
		code = ec.Code
	}
	logx.L().Error("run could not start", "error", scrub.Default.String(err.Error()))
	errCode := contract.ErrInternal
	switch code {
	case exitcode.Config:
		errCode = contract.ErrConfig
	case exitcode.Refused:
		errCode = contract.ErrPlan
	}
	r.FailEarly(ctx, errCode, err)
	return code
}
