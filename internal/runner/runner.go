// Package runner is the work of the backup, maintain and run commands:
// the overlap guard, status.json and its heartbeat, the reports, and the
// items and destinations of a plan.
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/exitcode"
	"github.com/brewless/backup/internal/ids"
	"github.com/brewless/backup/internal/logx"
	"github.com/brewless/backup/internal/s3"
	"github.com/brewless/backup/internal/schedule"
	"github.com/brewless/backup/internal/scrub"
	"github.com/brewless/backup/internal/scw"
	"github.com/brewless/backup/internal/state"
	"github.com/brewless/backup/internal/version"
	"github.com/brewless/backup/internal/webhook"
)

// Timings of the contract, variables so tests can shorten them.
var (
	HeartbeatEvery = 60 * time.Second
	StaleAfter     = 10 * time.Minute
	// MaxResend is how many unreported runs a run resends first.
	MaxResend = 20
)

// Runner is one run.
type Runner struct {
	Env     *Env
	Command string // backup | maintain | run
	Trigger string // schedule | manual | cli | rollout
	// RequestID is the request a `run` was started for, if any.
	RequestID string
	RunID     string
	Started   time.Time
	// Source is backup's --source: contract.SourceCopy, the job's (the
	// default), or contract.SourceMount, the temporary Instance's.
	Source string
	// PointRun is the job run whose recovery point a --source mount run
	// joins (--run): its snapshots carry run:<PointRun>, its reports the
	// run id <PointRun>-mount.
	PointRun string

	Store *state.Store
	Hook  *webhook.Sender
	API   *scw.Client
	Now   func() time.Time

	Plan       *contract.Plan
	PlanRaw    []byte
	status     *contract.Status
	statusETag string
	stmu       sync.Mutex
	item       string
	abandoned  bool
	stopBeat   chan struct{}
	beatDone   chan struct{}
	selfExe    string
	// consist is application-consistent mode for this run (consistent.go).
	consist *consistent
}

// pointRun is the run id in the snapshots' run: tag: the recovery point.
func (r *Runner) pointRun() string {
	if r.PointRun != "" {
		return r.PointRun
	}
	return r.RunID
}

// New prepares a run from the environment.
func New(env *Env, command, trigger string) *Runner {
	now := time.Now
	r := &Runner{Env: env, Command: command, Trigger: trigger, RunID: ids.UUID(), Now: now}
	if env.JobRunID != "" {
		r.RunID = env.JobRunID
	}
	r.Started = contract.Time(now())
	pathStyle := env.S3Endpoint != ""
	c := s3.New(env.S3EndpointFor(env.StateRegion), env.StateRegion, env.AccessKey, env.SecretKey, pathStyle)
	r.Store = state.New(c, env.StateBucket, env.StatePrefix)
	r.Hook = webhook.New(env.WebhookURL, env.WebhookSecret)
	if env.WebhookDelays != nil {
		r.Hook.Delays = env.WebhookDelays
	}
	r.API = scw.New(env.APIBase, env.SecretKey)
	r.selfExe, _ = os.Executable()
	return r
}

func (r *Runner) now() time.Time { return contract.Time(r.Now()) }

func (r *Runner) log() *logLike { return &logLike{run: r.RunID, cmd: r.Command} }

type logLike struct{ run, cmd string }

func (l *logLike) Info(msg string, args ...any) {
	logx.L().Info(msg, append([]any{"run_id", l.run, "command", l.cmd}, args...)...)
}
func (l *logLike) Warn(msg string, args ...any) {
	logx.L().Warn(msg, append([]any{"run_id", l.run, "command", l.cmd}, args...)...)
}
func (l *logLike) Error(msg string, args ...any) {
	logx.L().Error(msg, append([]any{"run_id", l.run, "command", l.cmd}, args...)...)
}

// cerr makes a contract error with a scrubbed, bounded message.
func cerr(code string, err error) *contract.Error {
	if err == nil {
		return nil
	}
	msg := scrub.Default.String(err.Error())
	if len(msg) > 1000 {
		msg = msg[:997] + "..."
	}
	return &contract.Error{Code: code, Message: msg}
}

func (r *Runner) report(event string, data any) contract.Report {
	return contract.Report{Version: 1, Event: event, Environment: r.Env.Environment, RunID: r.RunID, At: r.now(), Data: data}
}

func marshal(rep contract.Report) []byte {
	b, _ := json.Marshal(rep)
	return b
}

// Refused is returned by Begin when the run must not go on.
type Refused struct {
	Reason  string
	Running string
	Err     error
}

func (e *Refused) Error() string {
	if e.Err != nil {
		return "refused (" + e.Reason + "): " + e.Err.Error()
	}
	return "refused (" + e.Reason + ")"
}

// LoadPlan reads and checks plan.json.
func (r *Runner) LoadPlan(ctx context.Context) error {
	raw, err := r.Store.PlanRaw(ctx)
	if s3.IsNotFound(err) {
		return exitcode.With(exitcode.Config, errors.New("no plan.json in the state bucket"))
	}
	if err != nil {
		return exitcode.With(exitcode.Config, fmt.Errorf("reading plan.json: %w", err))
	}
	p, err := contract.ParsePlan(raw, r.Env.Environment)
	switch {
	case errors.Is(err, contract.ErrVersionTooNew):
		return &Refused{Reason: "version_too_new", Err: err}
	case errors.Is(err, contract.ErrWrongEnvironment):
		return &Refused{Reason: "wrong_environment", Err: fmt.Errorf("plan.json is for environment %s", p.Environment)}
	case err != nil:
		return exitcode.With(exitcode.Refused, err)
	}
	r.Plan, r.PlanRaw = p, raw
	return nil
}

// Begin runs the overlap guard, writes status.json, starts the heartbeat,
// resends unreported runs and reports run.started.
func (r *Runner) Begin(ctx context.Context) error {
	st, etag, err := r.Store.Status(ctx)
	if errors.Is(err, contract.ErrVersionTooNew) {
		return &Refused{Reason: "version_too_new", Err: err}
	}
	if err != nil {
		return exitcode.With(exitcode.Failed, fmt.Errorf("reading status.json: %w", err))
	}
	now := r.now()
	if st == nil {
		st = &contract.Status{Version: 1, Environment: r.Env.Environment, Unreported: []string{}, Destinations: map[string]*contract.DestStatus{}}
	}
	if st.Destinations == nil {
		st.Destinations = map[string]*contract.DestStatus{}
	}
	if st.Unreported == nil {
		st.Unreported = []string{}
	}
	if st.Running != nil && st.Running.RunID != r.RunID {
		if now.Sub(st.Running.HeartbeatAt) < StaleAfter {
			id := st.Running.RunID
			return &Refused{Reason: "overlap", Running: id}
		}
		// A dead run: record it as failed/abandoned and take over.
		r.recordAbandoned(ctx, st)
		r.abandoned = true
	}
	st.Runner = version.Version
	st.UpdatedAt = now
	st.Running = &contract.Running{RunID: r.RunID, Command: r.Command, StartedAt: r.Started, HeartbeatAt: now}
	r.status = st
	ifNone := ""
	if etag == "" {
		ifNone = "*"
	}
	newTag, err := r.Store.PutStatus(ctx, st, etag, ifNone)
	if s3.IsStatus(err, 412) {
		return &Refused{Reason: "overlap", Err: errors.New("status.json changed while starting")}
	}
	if err != nil && (s3.IsStatus(err, 501) || s3.IsStatus(err, 400)) {
		// A store without conditional writes: write unconditionally.
		newTag, err = r.Store.PutStatus(ctx, st, "", "")
	}
	if err != nil {
		return exitcode.With(exitcode.Failed, fmt.Errorf("writing status.json: %w", err))
	}
	r.statusETag = newTag
	r.startHeartbeat()
	r.resendUnreported(ctx)
	var jobRun *string
	if r.Env.JobRunID != "" {
		j := r.Env.JobRunID
		jobRun = &j
	}
	started := r.report(contract.EventRunStarted, contract.RunStarted{Command: r.Command, Trigger: r.Trigger, Runner: version.Version, JobRunID: jobRun})
	if err := r.Hook.Once(ctx, marshal(started)); err != nil {
		r.log().Warn("run.started not delivered; the run goes on", "error", scrub.Default.String(err.Error()))
	}
	r.log().Info("run started", "trigger", r.Trigger, "runner", version.Version)
	return nil
}

// ReleaseLocks removes every restic lock from the environment's
// repositories after this run took over from a dead one (contract "The
// overlap guard"), for every command: the dead run's lock would otherwise
// stay until restic counts it stale after 30 minutes, and an exclusive
// command (check, forget, prune, tag) would fail on it. A destination that
// cannot be reached or has no repository yet is left alone; a failure is
// logged and the command goes on, so its own restic call reports the lock.
func (r *Runner) ReleaseLocks(ctx context.Context) {
	if !r.abandoned || r.Plan == nil || r.Env.RepositoryPassword == "" {
		return
	}
	for _, d := range r.Plan.Destinations {
		if ok, err := r.preflight(ctx, d); err != nil || !ok {
			continue
		}
		repo, err := r.Repo(d, r.Env.RepositoryPassword)
		if err != nil {
			continue
		}
		if err := repo.Unlock(ctx); err != nil {
			r.log().Warn("restic unlock --remove-all failed", "destination", d.ID, "error", scrub.Default.String(err.Error()))
			continue
		}
		r.log().Info("removed the dead run's restic locks", "destination", d.ID)
	}
}

func (r *Runner) recordAbandoned(ctx context.Context, st *contract.Status) {
	old := st.Running
	r.log().Warn("previous run stopped sending heartbeats; taking over", "abandoned_run", old.RunID, "heartbeat_at", old.HeartbeatAt)
	fin := contract.RunFinished{
		Command: old.Command, Status: contract.StatusFailed, StartedAt: old.StartedAt, FinishedAt: old.HeartbeatAt,
		Items: []contract.ItemResult{}, Destinations: []contract.DestResult{},
		Error: &contract.Error{Code: contract.ErrAbandoned, Message: "the run stopped without finishing (no heartbeat for 10 minutes)"},
	}
	rep := contract.Report{Version: 1, Event: contract.EventRunFinished, Environment: r.Env.Environment, RunID: old.RunID, At: r.now(), Data: fin}
	if err := r.Store.PutRun(ctx, &state.RunFile{Report: rep}); err != nil {
		r.log().Warn("could not record the abandoned run", "error", err.Error())
	}
	st.Last = &contract.Last{RunID: old.RunID, Command: old.Command, Status: contract.StatusFailed, StartedAt: old.StartedAt, FinishedAt: old.HeartbeatAt, Reported: false}
	st.Unreported = appendUnique(st.Unreported, old.RunID)
	st.Running = nil
}

func appendUnique(list []string, id string) []string {
	for _, x := range list {
		if x == id {
			return list
		}
	}
	return append(list, id)
}

func remove(list []string, id string) []string {
	out := list[:0:0]
	for _, x := range list {
		if x != id {
			out = append(out, x)
		}
	}
	return out
}

// resendUnreported resends runs from runs/ (oldest first, at most 20), one
// attempt each, and stops at the first failure: the control plane is
// still unreachable, and this run's own report will retry.
func (r *Runner) resendUnreported(ctx context.Context) {
	r.stmu.Lock()
	list := append([]string(nil), r.status.Unreported...)
	r.stmu.Unlock()
	if len(list) == 0 {
		return
	}
	if len(list) > MaxResend {
		list = list[:MaxResend]
	}
	for _, id := range list {
		events, err := r.Store.Run(ctx, id)
		if s3.IsNotFound(err) {
			r.markReported(id)
			continue
		}
		if err != nil {
			r.log().Warn("could not read an unreported run", "unreported_run", id, "error", err.Error())
			return
		}
		for _, ev := range events {
			if err := r.Hook.Once(ctx, ev); err != nil && !errors.Is(err, webhook.ErrPermanent) {
				r.log().Warn("resending stopped: webhook unreachable", "unreported_run", id, "error", scrub.Default.String(err.Error()))
				return
			}
		}
		r.log().Info("resent an unreported run", "unreported_run", id)
		r.markReported(id)
	}
	r.writeStatus(ctx)
}

func (r *Runner) markReported(id string) {
	r.stmu.Lock()
	defer r.stmu.Unlock()
	r.status.Unreported = remove(r.status.Unreported, id)
	if r.status.Last != nil && r.status.Last.RunID == id {
		r.status.Last.Reported = true
	}
}

// SetItem names the item being worked on in the heartbeat.
func (r *Runner) SetItem(name string) {
	r.stmu.Lock()
	r.item = name
	r.stmu.Unlock()
}

func (r *Runner) writeStatus(ctx context.Context) {
	r.stmu.Lock()
	st := *r.status
	now := r.now()
	st.UpdatedAt = now
	if st.Running != nil {
		run := *st.Running
		run.HeartbeatAt = now
		if r.item != "" {
			it := r.item
			run.Item = &it
		} else {
			run.Item = nil
		}
		st.Running = &run
		r.status.Running = &run
	}
	r.status.UpdatedAt = now
	r.stmu.Unlock()
	if _, err := r.Store.PutStatus(ctx, &st, "", ""); err != nil {
		r.log().Warn("could not write status.json", "error", err.Error())
	}
}

func (r *Runner) startHeartbeat() {
	r.stopBeat = make(chan struct{})
	r.beatDone = make(chan struct{})
	go func() {
		defer close(r.beatDone)
		t := time.NewTicker(HeartbeatEvery)
		defer t.Stop()
		for {
			select {
			case <-r.stopBeat:
				return
			case <-t.C:
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				r.writeStatus(ctx)
				cancel()
			}
		}
	}()
}

func (r *Runner) stopHeartbeat() {
	if r.stopBeat != nil {
		close(r.stopBeat)
		<-r.beatDone
		r.stopBeat = nil
	}
}

// Deadline is when new work stops: BB_DEADLINE or the plan's run_seconds.
func (r *Runner) Deadline() time.Time {
	d := r.Env.Deadline
	if r.Plan != nil && r.Plan.Limits.RunSeconds > 0 {
		pd := r.Started.Add(time.Duration(r.Plan.Limits.RunSeconds) * time.Second)
		if d.IsZero() || pd.Before(d) {
			d = pd
		}
	}
	return d
}

// PastDeadline reports whether new work must not start.
func (r *Runner) PastDeadline() bool {
	d := r.Deadline()
	return !d.IsZero() && r.Now().After(d)
}

// Finish writes runs/<run_id>.json and status.json, reports, and returns
// the exit code. extra are reports of the run other than run.finished
// (destination.tested, restore.finished, key.removed); they are stored for
// resending. A key.handover is sent by the caller before Finish.
func (r *Runner) Finish(ctx context.Context, fin contract.RunFinished, extra []contract.Report, dests map[string]*contract.DestStatus) int {
	r.stopHeartbeat()
	fin.FinishedAt = r.now()
	if fin.Items == nil {
		fin.Items = []contract.ItemResult{}
	}
	if fin.Destinations == nil {
		fin.Destinations = []contract.DestResult{}
	}
	rep := r.report(contract.EventRunFinished, fin)
	rf := &state.RunFile{Report: rep, Events: extra}
	if err := r.Store.PutRun(ctx, rf); err != nil {
		r.log().Error("could not write the run's report to the state bucket", "error", err.Error())
	}

	r.stmu.Lock()
	r.status.Running = nil
	r.item = ""
	r.status.Last = &contract.Last{RunID: r.RunID, Command: r.Command, Status: fin.Status, StartedAt: fin.StartedAt, FinishedAt: fin.FinishedAt, Reported: false}
	r.status.Unreported = appendUnique(r.status.Unreported, r.RunID)
	if fin.Status == contract.StatusSuccessful && r.Command == "backup" {
		t := fin.FinishedAt
		r.status.LastSuccessAt = &t
	}
	for id, d := range dests {
		r.status.Destinations[id] = d
	}
	if r.Plan != nil {
		if next, err := schedule.Next(r.Plan.Schedule, r.Plan.Timezone, r.Now()); err == nil {
			r.status.NextRunAt = &next
		}
	}
	// Keep the list bounded: the oldest beyond 200 are in runs/ anyway.
	if n := len(r.status.Unreported); n > 200 {
		r.status.Unreported = r.status.Unreported[n-200:]
	}
	r.stmu.Unlock()
	r.writeStatus(ctx)

	delivered := true
	for _, ev := range append(append([]contract.Report{}, extra...), rep) {
		if err := r.Hook.Send(ctx, marshal(ev)); err != nil {
			delivered = false
			r.log().Warn("report not delivered; left in unreported", "event", ev.Event, "error", scrub.Default.String(err.Error()))
			break
		}
	}
	if delivered {
		r.markReported(r.RunID)
		r.writeStatus(ctx)
	}
	r.log().Info("run finished", "status", fin.Status, "reported", delivered)
	switch fin.Status {
	case contract.StatusSuccessful:
		return exitcode.OK
	case contract.StatusPartial:
		return exitcode.Partial
	default:
		return exitcode.Failed
	}
}

// ReportRefused sends run.refused (one attempt) and returns exit code 4.
func (r *Runner) ReportRefused(ctx context.Context, ref *Refused) int {
	var running *string
	if ref.Running != "" {
		running = &ref.Running
	}
	refused := contract.RunRefused{Command: r.Command, Reason: ref.Reason, RunningRunID: running}
	if r.RequestID != "" {
		id := r.RequestID
		refused.Request = &id
	}
	rep := r.report(contract.EventRunRefused, refused)
	if err := r.Hook.Once(ctx, marshal(rep)); err != nil {
		r.log().Warn("run.refused not delivered", "error", scrub.Default.String(err.Error()))
	}
	r.log().Warn("run refused", "reason", ref.Reason, "error", errString(ref.Err))
	return exitcode.Refused
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return scrub.Default.String(err.Error())
}

// FailEarly reports a run that could not start (configuration error): a
// run.finished with status failed, when the webhook is configured.
func (r *Runner) FailEarly(ctx context.Context, code string, err error) {
	fin := contract.RunFinished{Command: r.Command, Status: contract.StatusFailed, StartedAt: r.Started, FinishedAt: r.now(),
		Items: []contract.ItemResult{}, Destinations: []contract.DestResult{}, Error: cerr(code, err)}
	if r.Env.WebhookURL != "" && r.Env.WebhookSecret != "" {
		if serr := r.Hook.Once(ctx, marshal(r.report(contract.EventRunFinished, fin))); serr != nil {
			r.log().Warn("failure report not delivered", "error", scrub.Default.String(serr.Error()))
		}
	}
}

// sortedKeys of a map.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
