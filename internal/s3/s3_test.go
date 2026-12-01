package s3

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// The example from AWS's SigV4 documentation for S3 (GET Object).
func TestSigV4Vector(t *testing.T) {
	c := New("https://s3.amazonaws.com", "us-east-1", "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", false)
	c.now = func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) }
	u, _ := c.url("examplebucket", "test.txt", nil)
	req, _ := http.NewRequest("GET", u.String(), nil)
	req.URL = u
	req.Header.Set("Range", "bytes=0-9")
	c.sign(req, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")
	auth := req.Header.Get("Authorization")
	want := "Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if !strings.HasSuffix(auth, want) || !strings.Contains(auth, "SignedHeaders=host;range;x-amz-content-sha256;x-amz-date") {
		t.Fatalf("got %s", auth)
	}
}

func TestEncoding(t *testing.T) {
	if got := encodePath("/b/a b/ü+x"); got != "/b/a%20b/%C3%BC%2Bx" {
		t.Fatal(got)
	}
	c := New("http://localhost:9000", "r", "a", "s", true)
	u, _ := c.url("bkt", "k y", map[string][]string{"prefix": {"a/b c"}, "list-type": {"2"}})
	if u.RawQuery != "list-type=2&prefix=a%2Fb%20c" || u.EscapedPath() != "/bkt/k%20y" {
		t.Fatal(u.RawQuery, u.EscapedPath())
	}
}
