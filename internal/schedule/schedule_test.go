package schedule

import (
	"testing"
	"time"

	"github.com/brewless/backup/internal/contract"
)

func TestNext(t *testing.T) {
	now := time.Date(2026, 12, 1, 2, 40, 0, 0, time.UTC) // 03:40 in Amsterdam
	n, _ := Next(contract.Schedule{Kind: "daily", At: "03:30"}, "Europe/Amsterdam", now)
	if !n.Equal(time.Date(2026, 12, 2, 2, 30, 0, 0, time.UTC)) {
		t.Fatal(n)
	}
	m := 15
	n, _ = Next(contract.Schedule{Kind: "hourly", Minute: &m}, "Europe/Amsterdam", now)
	if !n.Equal(time.Date(2026, 12, 1, 3, 15, 0, 0, time.UTC)) {
		t.Fatal(n)
	}
	n, err := Next(contract.Schedule{Kind: "cron", Expression: "0 */6 * * *"}, "UTC", now)
	if err != nil || !n.Equal(time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)) {
		t.Fatal(n, err)
	}
}
