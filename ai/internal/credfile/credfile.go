// Package credfile reads and writes the JSON files sign-ins are kept in.
// The files are shared with the CLIs that write them (Codex CLI, Claude
// Code), so a write keeps the fields harness does not use, and never leaves
// a file half written: it may hold the only valid refresh token.
package credfile

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Read returns the JSON object at path, or nil when there is no file.
func Read(path string) (map[string]json.RawMessage, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path the program or the CLI's configuration chose
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return doc, nil
}

// Write replaces the file at path with doc, readable by its owner only,
// creating its directory when missing.
func Write(path string, doc map[string]json.RawMessage) error {
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".credentials-*.json")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Set stores value under key in doc as JSON.
func Set(doc map[string]json.RawMessage, key string, value any) {
	doc[key], _ = json.Marshal(value)
}
