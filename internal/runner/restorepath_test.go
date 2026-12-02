package runner

import (
	"errors"
	"testing"

	"github.com/brewless/backup/internal/contract"
)

func TestRestoreKeyStaysUnderPrefix(t *testing.T) {
	for _, c := range []struct{ prefix, key, want string }{
		{"restore-01mab2c3d4e5f6g7h8j9k0m1n2/", "a/b.txt", "restore-01mab2c3d4e5f6g7h8j9k0m1n2/a/b.txt"},
		{"/restored", "a.txt", "restored/a.txt"},
		{"", "a/b.txt", "a/b.txt"},
		{"x/", "a//b.txt", "x/a/b.txt"},
	} {
		f, err := restoreKeyFunc(c.prefix)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := f(c.key); err != nil || got != c.want {
			t.Errorf("%q + %q = %q (%v), want %q", c.prefix, c.key, got, err, c.want)
		}
	}
	f, _ := restoreKeyFunc("restore-x/")
	for _, key := range []string{"../live.txt", "a/../../live.txt", "", "/", ".."} {
		if got, err := f(key); !errors.Is(err, contract.ErrUnsafePath) {
			t.Errorf("key %q gave %q, %v; want a refusal", key, got, err)
		}
	}
	for _, p := range []string{"../", "a/../b/", "./x/", "x/.", ".."} {
		if _, err := restoreKeyFunc(p); !errors.Is(err, contract.ErrUnsafePath) {
			t.Errorf("prefix %q was accepted", p)
		}
	}
}
