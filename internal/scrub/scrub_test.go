package scrub

import (
	"bytes"
	"strings"
	"testing"
)

func TestKnownValues(t *testing.T) {
	s := New()
	s.Add("Zx9-runner-key-AbCdEf0123456789", "short")
	out := s.String("password is Zx9-runner-key-AbCdEf0123456789 and short stays")
	if strings.Contains(out, "Zx9-runner") || !strings.Contains(out, "short stays") {
		t.Fatal(out)
	}
}

func TestPatterns(t *testing.T) {
	s := New()
	cases := map[string]string{
		"postgres://app:s3cr3tPass@db.example:5432/x":                                   "s3cr3tPass",
		"https://s3.fr-par.scw.cloud/b/k?X-Amz-Algorithm=AWS4&X-Amz-Signature=abcdef12": "abcdef12",
		"https://dl.example/backup.pg_dump?token=tok123456789":                          "tok123456789",
		`{"DB_PASSWORD": "hunter2hunter2"}`:                                             "hunter2hunter2",
		"api_key=abcdef0123":                                                            "abcdef0123",
		"Authorization: AWS4-HMAC-SHA256 Credential=AKIAX/2026, Signature=ff00ff":       "Signature=ff00ff",
		"X-Auth-Token: 4b1c2d3e-aaaa-bbbb-cccc-1234567890ab":                            "4b1c2d3e",
		"APP_KEY=base64:Q2hhbmdlTWVQbGVhc2VDaGFuZ2VNZVBsZWFzZQ==":                       "Q2hhbmdlTWVQbGVhc2VDaGFuZ2VNZVBsZWFzZQ",
		"access key SCWABCDEFGHIJKLMNOPQ used":                                          "SCWABCDEFGHIJKLMNOPQ",
		"key b64 Kx7pQ2vT9sLm4Rz8Wn3Yc6Hd1Fg5Jb0Ae2Uo7Iy4Xq9= in text":                  "Kx7pQ2vT9sLm4Rz8Wn3Yc6Hd1Fg5Jb0Ae2Uo7Iy4Xq9",
		"-----BEGIN PRIVATE KEY-----\nMIIEv\n-----END PRIVATE KEY-----":                 "MIIEv",
	}
	for in, secret := range cases {
		if out := s.String(in); strings.Contains(out, secret) {
			t.Errorf("%q kept %q: %q", in, secret, out)
		}
	}
}

// Ids the reports and logs need stay readable.
func TestKeepsIDs(t *testing.T) {
	s := New()
	if p := "/tmp/TestEndToEnd123/b/buckets/src-0210d9df/img/logo.png"; s.String(p) != p {
		t.Fatalf("path changed: %q", s.String(p))
	}
	in := "snapshot 4f2a9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b of 01m4zwek75be66z5a1xnm9v2e1 run 59ee2b10-3c4d-4e5f-8a9b-0c1d2e3f4a5b bucket privasearch-production-originals"
	if out := s.String(in); out != in {
		t.Fatalf("changed: %q", out)
	}
}

func TestLineWriter(t *testing.T) {
	s := New()
	s.Add("topsecretvalue")
	var b bytes.Buffer
	w := s.Writer(&b)
	w.Write([]byte("a topsecret"))
	w.Write([]byte("value b\nnext topsecretvalue"))
	w.Close()
	if strings.Contains(b.String(), "topsecretvalue") || !strings.Contains(b.String(), "a "+Mask+" b\n") {
		t.Fatal(b.String())
	}
}
