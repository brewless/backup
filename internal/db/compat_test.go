package db

import (
	"bytes"
	"strings"
	"testing"
)

func TestCompatWriter(t *testing.T) {
	in := "SET statement_timeout = 0;\nSET transaction_timeout = 0;\nSET lock_timeout = 0;\nCREATE TABLE x (a int);\nSET transaction_timeout = 1;"
	for _, major := range []int{15, 18} {
		var b bytes.Buffer
		w := CompatWriter(&b, major)
		for _, chunk := range []string{in[:10], in[10:40], in[40:]} {
			w.Write([]byte(chunk))
		}
		Flush(w)
		got := b.String()
		has := strings.Contains(got, "SET transaction_timeout = 0;")
		if (major < 17) == has || !strings.Contains(got, "CREATE TABLE x") || !strings.HasSuffix(got, "SET transaction_timeout = 1;") {
			t.Errorf("major %d: %q", major, got)
		}
	}
}
