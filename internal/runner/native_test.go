package runner

import (
	"testing"
	"time"

	"github.com/brewless/backup/internal/scw"
)

func TestPickNativeBackupTakesALinkBrewlessPrepared(t *testing.T) {
	now := time.Date(2026, 12, 11, 2, 30, 0, 0, time.UTC)
	link := "https://s3.fr-par.scw.cloud/rdb/export.custom?X-Amz-Signature=x"
	until := now.Add(time.Hour)
	soon := now.Add(5 * time.Minute)
	backup := func(id, database string, age time.Duration, url *string, expires *time.Time) scw.Backup {
		return scw.Backup{ID: id, Status: "ready", DatabaseName: database, CreatedAt: now.Add(-age), DownloadURL: url, DownloadURLExpiresAt: expires}
	}

	cases := []struct {
		name     string
		backups  []scw.Backup
		wantID   string
		wantLink string
	}{
		{"the newest without a link is exported by the runner", []scw.Backup{backup("old", "brewless", 20*time.Hour, nil, nil), backup("new", "brewless", time.Hour, nil, nil)}, "new", ""},
		{"a prepared link wins over a newer backup without one", []scw.Backup{backup("linked", "brewless", 2*time.Hour, &link, &until), backup("new", "brewless", time.Hour, nil, nil)}, "linked", link},
		{"a link that ends within the margin is prepared again", []scw.Backup{backup("linked", "brewless", time.Hour, &link, &soon)}, "linked", ""},
		{"another database's link is not taken", []scw.Backup{backup("other", "reports", time.Hour, &link, &until)}, "", ""},
		{"a link on a backup past 26 hours is not taken", []scw.Backup{backup("stale", "brewless", 27*time.Hour, &link, &until)}, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, got := pickNativeBackup(c.backups, false, "brewless", now)
			id := ""
			if b != nil {
				id = b.ID
			}
			if id != c.wantID || got != c.wantLink {
				t.Fatalf("got %q %q, want %q %q", id, got, c.wantID, c.wantLink)
			}
		})
	}
}
