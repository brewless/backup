// Package schedule computes next_run_at from the plan's schedule. The cron
// triggers themselves live at Scaleway; this is only for status.json.
package schedule

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/brewless/backup/internal/contract"
)

// Next returns the first scheduled time after now, in UTC.
func Next(s contract.Schedule, timezone string, now time.Time) (time.Time, error) {
	loc, err := time.LoadLocation(timezone)
	if err != nil || timezone == "" {
		loc = time.UTC
	}
	local := now.In(loc)
	switch s.Kind {
	case "daily":
		h, m, err := parseHM(s.At)
		if err != nil {
			return time.Time{}, err
		}
		t := time.Date(local.Year(), local.Month(), local.Day(), h, m, 0, 0, loc)
		if !t.After(local) {
			t = time.Date(local.Year(), local.Month(), local.Day()+1, h, m, 0, 0, loc)
		}
		return t.UTC(), nil
	case "hourly":
		minute := 0
		if s.Minute != nil {
			minute = *s.Minute
		}
		t := time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), minute, 0, 0, loc)
		if !t.After(local) {
			t = t.Add(time.Hour)
		}
		return t.UTC(), nil
	case "cron":
		sched, err := cron.ParseStandard(s.Expression)
		if err != nil {
			return time.Time{}, fmt.Errorf("cron expression: %w", err)
		}
		return sched.Next(local).UTC(), nil
	}
	return time.Time{}, fmt.Errorf("unknown schedule kind %q", s.Kind)
}

func parseHM(s string) (int, int, error) {
	hs, ms, ok := strings.Cut(s, ":")
	if !ok {
		return 0, 0, fmt.Errorf("bad time %q", s)
	}
	h, err1 := strconv.Atoi(hs)
	m, err2 := strconv.Atoi(ms)
	if err1 != nil || err2 != nil || h > 23 || m > 59 {
		return 0, 0, fmt.Errorf("bad time %q", s)
	}
	return h, m, nil
}
