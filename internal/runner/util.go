package runner

import (
	"encoding/json"

	"github.com/brewless/backup/internal/ids"
)

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

func idsRecovery() string { return ids.RecoveryKey() }
