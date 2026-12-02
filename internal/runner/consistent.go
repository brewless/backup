package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/brewless/backup/internal/contract"
	"github.com/brewless/backup/internal/scrub"
	"github.com/brewless/backup/internal/webhook"
)

// Application-consistent mode (contract, "Application-consistent mode", BL-403):
// the runner asks the control plane to put the application in maintenance mode
// before the first database and to bring it back when the plan's scope ends, at
// max_seconds at the latest, and whenever the run ends.

// askTimeout is how long the control plane may take to run the maintenance
// command in the application; its command route answers within 60 seconds.
const askTimeout = 70 * time.Second

// consistent is the state of maintenance mode for one run.
type consistent struct {
	mu     sync.Mutex
	plan   *contract.Consistent
	asked  bool
	down   bool
	ended  bool
	result *contract.Maintenance
	timer  *time.Timer
}

// consistentStep is the backup loop's hook: called with each item before it
// is taken, and with an empty item when the items are done. It puts the
// application down before the first database, brings it back when the scope
// ends, and returns the item as it is to be taken: a database while the
// application is down is dumped directly, because a native backup was made
// before it went down.
func (r *Runner) consistentStep(ctx context.Context, it contract.Item, fin *contract.RunFinished) contract.Item {
	if r.Plan == nil || r.Plan.Consistent == nil || r.Command != "backup" {
		return it
	}
	c := r.consistentState()
	if it.ID == "" {
		r.maintenanceUp(ctx, c, "done")
		fin.Maintenance = c.outcome()
		return it
	}
	if it.IsDatabase() && !c.wasAsked() {
		r.maintenanceDown(ctx, c)
		fin.Maintenance = c.outcome()
	}
	if !it.IsDatabase() && c.plan.Scope != "run" {
		r.maintenanceUp(ctx, c, "done")
		fin.Maintenance = c.outcome()
	}
	if it.IsDatabase() && c.isDown() && it.Method == "native_export" {
		it.Method = "dump"
	}
	return it
}

// consistentResult marks an item taken while the application was down.
// The item must also have finished before the application came back.
func (r *Runner) consistentResult(res *contract.ItemResult) {
	if r.consist == nil || !r.consist.isDown() || res.Status != contract.StatusSuccessful {
		return
	}
	yes := true
	res.Consistent = &yes
}

func (r *Runner) consistentState() *consistent {
	if r.consist == nil {
		r.consist = &consistent{plan: r.Plan.Consistent}
	}
	return r.consist
}

func (c *consistent) wasAsked() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.asked }
func (c *consistent) isDown() bool   { c.mu.Lock(); defer c.mu.Unlock(); return c.down && !c.ended }

func (c *consistent) outcome() *contract.Maintenance {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.result == nil {
		return nil
	}
	m := *c.result
	return &m
}

func (r *Runner) maintenanceDown(ctx context.Context, c *consistent) {
	c.mu.Lock()
	c.asked = true
	c.mu.Unlock()
	maxSeconds := c.plan.MaxSeconds
	if maxSeconds <= 0 {
		maxSeconds = 1800
	}
	answer, err := r.ask(ctx, contract.EventMaintenanceDown, map[string]any{"scope": c.plan.Scope, "max_seconds": maxSeconds})
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case err != nil:
		c.result = &contract.Maintenance{Status: "failed", Reason: truncate(scrub.Default.String(err.Error()), 200)}
		r.log().Warn("maintenance mode not reached; the backup is crash-consistent", "error", c.result.Reason)
	case answer.Maintenance != "down":
		reason := answer.Reason
		if reason == "" {
			reason = "refused"
		}
		c.result = &contract.Maintenance{Status: "refused", Reason: truncate(reason, 200)}
		r.log().Warn("maintenance mode refused; the backup is crash-consistent", "reason", reason)
	default:
		t := r.now()
		c.down = true
		c.result = &contract.Maintenance{Status: "down", DownAt: &t}
		r.log().Info("application in maintenance mode", "max_seconds", maxSeconds)
		// At max_seconds the application comes back, whatever is running.
		c.timer = time.AfterFunc(time.Duration(maxSeconds)*time.Second, func() {
			r.maintenanceUp(context.WithoutCancel(ctx), c, "max_seconds")
		})
	}
}

// maintenanceUp brings the application back once. A failed run's caller
// passes reason "failed"; the control plane also lifts it by itself.
func (r *Runner) maintenanceUp(ctx context.Context, c *consistent, reason string) {
	c.mu.Lock()
	if !c.down || c.ended {
		c.mu.Unlock()
		return
	}
	c.ended = true
	if c.timer != nil {
		c.timer.Stop()
	}
	c.mu.Unlock()

	if _, err := r.ask(ctx, contract.EventMaintenanceUp, map[string]any{"reason": reason}); err != nil {
		r.log().Warn("maintenance mode not lifted by the runner; the control plane lifts it", "error", scrub.Default.String(err.Error()))
	}
	t := r.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.result.UpAt = &t
	if c.result.DownAt != nil {
		c.result.Seconds = int(t.Sub(*c.result.DownAt).Seconds())
	}
	if reason == "max_seconds" {
		c.result.Reason = "max_seconds"
	}
	r.log().Info("application out of maintenance mode", "reason", reason, "seconds", c.result.Seconds)
}

// consistentAbort brings the application back when a run ends early.
func (r *Runner) consistentAbort(ctx context.Context, fin *contract.RunFinished) {
	if r.consist == nil {
		return
	}
	r.maintenanceUp(ctx, r.consist, "failed")
	fin.Maintenance = r.consist.outcome()
}

type maintenanceAnswer struct {
	Maintenance string `json:"maintenance"`
	Reason      string `json:"reason"`
}

// ask sends one signed report and reads the control plane's answer. Once:
// a maintenance event is never resent, so a late one cannot put the
// application down.
func (r *Runner) ask(ctx context.Context, event string, data any) (maintenanceAnswer, error) {
	var answer maintenanceAnswer
	if r.Hook == nil || r.Hook.URL == "" {
		return answer, errors.New("no webhook URL")
	}
	body := marshal(r.report(event, data))
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.Hook.URL, bytes.NewReader(body))
	if err != nil {
		return answer, err
	}
	ts := r.Now().Unix()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "brewless-backup")
	req.Header.Set("X-Brewless-Timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("X-Brewless-Signature", webhook.Sign(r.Hook.Secret, ts, body))
	client := &http.Client{Timeout: askTimeout}
	if r.Hook.HTTP != nil && r.Hook.HTTP.Transport != nil {
		client.Transport = r.Hook.HTTP.Transport
	}
	resp, err := client.Do(req)
	if err != nil {
		return answer, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusOK {
		return answer, fmt.Errorf("control plane answered HTTP %d", resp.StatusCode)
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return answer, fmt.Errorf("control plane answer: %w", err)
	}
	return answer, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}
