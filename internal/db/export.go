package db

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/brewless/backup/internal/scrub"
)

// ExportURLEnv carries the download URL from the runner, through restic,
// to the internal export command. It never appears in an argument list.
const ExportURLEnv = "BB_INTERNAL_EXPORT_URL"

// ExportTOCEnv names the file the export writes the archive's TOC to.
const ExportTOCEnv = "BB_INTERNAL_EXPORT_TOC"

// ExportBytesEnv names the file the export writes the downloaded size to.
const ExportBytesEnv = "BB_INTERNAL_EXPORT_BYTES"

// StreamExport downloads a native backup and writes plain SQL to out:
// a custom-format archive goes through `pg_restore -f -`, a plain or gzipped
// SQL file is passed through (decompressed). It is run by restic as
// --stdin-from-command, so any failure fails the snapshot.
//
// When tocPath is set, `pg_restore -l` reads the same stream for meta.json.
func StreamExport(ctx context.Context, url string, out io.Writer, tocPath, bytesPath string) error {
	scrub.Default.Add(url)
	// The URL is the provider's presigned download link from its own API.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil) //nolint:gosec // G704: see above
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 0, Transport: &http.Transport{ResponseHeaderTimeout: 5 * time.Minute, Proxy: http.ProxyFromEnvironment}}
	resp, err := client.Do(req) //nolint:gosec // G704: the provider's own download URL
	if err != nil {
		return fmt.Errorf("download: %s", scrub.Default.String(err.Error()))
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("download: HTTP %d", resp.StatusCode)
	}
	counter := &countingReader{r: resp.Body}
	defer func() {
		if bytesPath != "" {
			_ = os.WriteFile(bytesPath, []byte(fmt.Sprint(counter.n)), 0o600)
		}
	}()
	br := bufio.NewReaderSize(counter, 1<<20)
	head, _ := br.Peek(5)
	var src io.Reader = br
	if len(head) >= 2 && head[0] == 0x1f && head[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return err
		}
		defer func() { _ = gz.Close() }()
		br = bufio.NewReaderSize(gz, 1<<20)
		head, _ = br.Peek(5)
		src = br
	}
	if !bytes.Equal(head, []byte("PGDMP")) {
		// Plain SQL already (a MySQL export, or a plain PostgreSQL dump).
		_, err := io.Copy(out, src)
		return err
	}
	return pgRestoreToSQL(ctx, src, out, tocPath)
}

// pgRestoreToSQL converts a custom-format archive on r to plain SQL on out.
func pgRestoreToSQL(ctx context.Context, r io.Reader, out io.Writer, tocPath string) error {
	conv := exec.CommandContext(ctx, "pg_restore", "-f", "-")
	conv.Env = baseEnv()
	conv.Stdout = out
	var convErr bytes.Buffer
	conv.Stderr = &convErr
	convIn, err := conv.StdinPipe()
	if err != nil {
		return err
	}
	if err := conv.Start(); err != nil {
		return err
	}

	var list *exec.Cmd
	var listIn io.WriteCloser
	var tocBuf bytes.Buffer
	var listDone sync.WaitGroup
	if tocPath != "" {
		list = exec.CommandContext(ctx, "pg_restore", "-l")
		list.Env = baseEnv()
		list.Stdout = &tocBuf
		list.Stderr = io.Discard
		if listIn, err = list.StdinPipe(); err == nil && list.Start() == nil {
			listDone.Add(1)
			go func() { defer listDone.Done(); _ = list.Wait() }()
		} else {
			listIn = nil
		}
	}

	// Copy to both; pg_restore -l stops reading after the TOC, after which
	// writes to it fail and are ignored.
	buf := make([]byte, 1<<20)
	var copyErr error
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if _, werr := convIn.Write(buf[:n]); werr != nil {
				copyErr = fmt.Errorf("pg_restore: %w", werr)
				break
			}
			if listIn != nil {
				if _, werr := listIn.Write(buf[:n]); werr != nil {
					listIn.Close()
					listIn = nil
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			copyErr = fmt.Errorf("download: %w", rerr)
			break
		}
	}
	convIn.Close()
	if listIn != nil {
		listIn.Close()
	}
	werr := conv.Wait()
	listDone.Wait()
	if tocPath != "" {
		_ = os.WriteFile(tocPath, tocBuf.Bytes(), 0o600)
	}
	if copyErr != nil {
		return copyErr
	}
	if werr != nil {
		return fmt.Errorf("pg_restore -f -: %w: %s", werr, scrub.Default.String(strings.TrimSpace(convErr.String())))
	}
	return nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// RunInternalExport is the body of `brewless-backup internal-export`.
func RunInternalExport(ctx context.Context) error {
	url := os.Getenv(ExportURLEnv)
	if url == "" {
		return errors.New("internal-export: no URL")
	}
	return StreamExport(ctx, url, os.Stdout, os.Getenv(ExportTOCEnv), os.Getenv(ExportBytesEnv))
}
