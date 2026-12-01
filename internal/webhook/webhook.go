// Package webhook signs and delivers reports to the control plane
// (contract "Reports to the control plane").
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

// MaxBody is the largest body the control plane accepts.
const MaxBody = 1 << 20

// Delays are the waits between the contract's retries: 5 retries after
// the first attempt, then the report stays in "unreported".
var Delays = []time.Duration{10 * time.Second, 30 * time.Second, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute}

// Sender delivers signed reports.
type Sender struct {
	URL    string
	Secret string
	HTTP   *http.Client
	Delays []time.Duration
	Now    func() time.Time
	Sleep  func(context.Context, time.Duration) error
}

// New returns a sender with the contract's retry delays.
func New(url, secret string) *Sender {
	return &Sender{URL: url, Secret: secret, HTTP: &http.Client{Timeout: 30 * time.Second}, Delays: Delays}
}

// Sign returns the signature header value for a body and timestamp.
func Sign(secret string, ts int64, body []byte) string {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(strconv.FormatInt(ts, 10)))
	h.Write([]byte("."))
	h.Write(body)
	return "sha256=" + hex.EncodeToString(h.Sum(nil))
}

// Verify checks a signature as the control plane does (used in tests and
// documented for implementers): constant time, 5-minute window.
func Verify(secret, tsHeader, sigHeader string, body []byte, now time.Time) error {
	ts, err := strconv.ParseInt(tsHeader, 10, 64)
	if err != nil {
		return errors.New("bad timestamp")
	}
	if d := now.Unix() - ts; d > 300 || d < -300 {
		return errors.New("timestamp outside the window")
	}
	if len(body) > MaxBody {
		return errors.New("body too large")
	}
	if !hmac.Equal([]byte(Sign(secret, ts, body)), []byte(sigHeader)) {
		return errors.New("bad signature")
	}
	return nil
}

// ErrPermanent marks a refusal that retrying will not change (4xx other than 408/429).
var ErrPermanent = errors.New("refused by the control plane")

// Once makes one attempt, with a fresh timestamp and signature.
func (s *Sender) Once(ctx context.Context, body []byte) error {
	if s.URL == "" {
		return errors.New("no webhook URL")
	}
	if len(body) > MaxBody {
		return fmt.Errorf("report of %d bytes is over the 1 MiB limit: %w", len(body), ErrPermanent)
	}
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	ts := now.Unix()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "brewless-backup")
	req.Header.Set("X-Brewless-Timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("X-Brewless-Signature", Sign(s.Secret, ts, body))
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	resp.Body.Close()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == 408 || resp.StatusCode == 429 || resp.StatusCode >= 500:
		return fmt.Errorf("webhook answered HTTP %d", resp.StatusCode)
	default:
		return fmt.Errorf("webhook answered HTTP %d: %w", resp.StatusCode, ErrPermanent)
	}
}

// Send tries once and then after each of the delays. It stops early on a
// permanent refusal or when ctx ends.
func (s *Sender) Send(ctx context.Context, body []byte) error {
	sleep := s.Sleep
	if sleep == nil {
		sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	err := s.Once(ctx, body)
	for _, d := range s.Delays {
		if err == nil || errors.Is(err, ErrPermanent) {
			return err
		}
		if serr := sleep(ctx, d); serr != nil {
			return err
		}
		err = s.Once(ctx, body)
	}
	return err
}
