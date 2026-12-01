// Package schematest validates documents against the contract's JSON
// Schemas (contract/schemas, draft-07). Only tests import it.
package schematest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Dir is the contract directory of this repository.
func Dir() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "contract")
}

var (
	mu      sync.Mutex
	schemas = map[string]*jsonschema.Schema{}
)

// Schema compiles contract/schemas/<name>.schema.json once.
func Schema(name string) (*jsonschema.Schema, error) {
	mu.Lock()
	defer mu.Unlock()
	if s, ok := schemas[name]; ok {
		return s, nil
	}
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	path := filepath.Join(Dir(), "schemas", name+".schema.json")
	s, err := c.Compile(path)
	if err != nil {
		return nil, err
	}
	schemas[name] = s
	return s, nil
}

// Validate checks a JSON document (bytes, or any value marshalled first).
func Validate(name string, doc any) error {
	var raw []byte
	switch d := doc.(type) {
	case []byte:
		raw = d
	default:
		b, err := json.Marshal(d)
		if err != nil {
			return err
		}
		raw = b
	}
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("not JSON: %w", err)
	}
	s, err := Schema(name)
	if err != nil {
		return err
	}
	return s.Validate(v)
}

// ReadExample reads contract/examples/<file>.
func ReadExample(file string) ([]byte, error) {
	return os.ReadFile(filepath.Join(Dir(), "examples", file))
}
