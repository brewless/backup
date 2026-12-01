// Package ids makes run ids and random secrets.
package ids

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"
)

// UUID returns a random version 4 UUID.
func UUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// RunnerKey returns a new runner key: 32 random bytes, base64 (contract "Keys").
func RunnerKey() string {
	return base64.StdEncoding.EncodeToString(random(32))
}

// RecoveryKey returns a new recovery key password: 32 random bytes, base64url.
func RecoveryKey() string {
	return base64.RawURLEncoding.EncodeToString(random(32))
}

func random(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

var ulidRe = regexp.MustCompile(`^[0-9a-hjkmnp-tv-z]{26}$`)

// IsULID reports whether s is a lower-case ULID as the contract writes them.
func IsULID(s string) bool { return ulidRe.MatchString(s) }

// Item10 is the last 10 characters of a ULID, as used in secret names.
func Item10(ulid string) string {
	if len(ulid) < 10 {
		return ulid
	}
	return strings.ToLower(ulid[len(ulid)-10:])
}
