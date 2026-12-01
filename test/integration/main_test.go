//go:build integration

package integration

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/brewless/backup/internal/s3"
)

// TestMain waits for the service containers to accept connections.
func TestMain(m *testing.M) {
	deadline := time.Now().Add(3 * time.Minute)
	wait := func(name string, ok func() error) {
		for {
			err := ok()
			if err == nil {
				return
			}
			if time.Now().After(deadline) {
				fmt.Fprintf(os.Stderr, "%s not ready: %v\n", name, err)
				os.Exit(1)
			}
			time.Sleep(time.Second)
		}
	}
	if ep := os.Getenv("BB_IT_S3"); ep != "" {
		c := s3.New(ep, "fr-par", os.Getenv("BB_IT_S3_ACCESS"), os.Getenv("BB_IT_S3_SECRET"), true)
		wait("minio", func() error {
			_, err := c.Versioning(context.Background(), "readiness-probe")
			if err != nil && (s3.IsNotFound(err) || strings.Contains(err.Error(), "NoSuchBucket")) {
				return nil
			}
			return err
		})
	}
	for _, f := range strings.Fields(os.Getenv("BB_IT_PG")) {
		host, _, _ := strings.Cut(f, ":")
		wait(host, func() error {
			cmd := exec.Command("psql", "-X", "-At", "-h", host, "-U", "postgres", "-d", "postgres", "-c", "select 1")
			cmd.Env = append(os.Environ(), "PGPASSWORD="+os.Getenv("BB_IT_PG_PASSWORD"), "PGSSLMODE=disable", "PGCONNECT_TIMEOUT=2")
			return cmd.Run()
		})
	}
	if h := os.Getenv("BB_IT_MARIADB"); h != "" {
		wait(h, func() error {
			cmd := exec.Command("mariadb", "-h", h, "-u", "root", "-e", "select 1")
			cmd.Env = append(os.Environ(), "MYSQL_PWD="+os.Getenv("BB_IT_MARIADB_PASSWORD"))
			return cmd.Run()
		})
	}
	os.Exit(m.Run())
}
