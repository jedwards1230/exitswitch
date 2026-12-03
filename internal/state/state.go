// Package state persists the last chosen location id.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const maxStateSize = 4096

type document struct {
	ID string `json:"id"`
}

// Load returns the location id stored at path. A missing file yields
// ("", nil); an unreadable or malformed file yields an error.
func Load(path string) (string, error) {
	f, err := os.Open(filepath.Clean(path))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("opening state file: %w", err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxStateSize))
	if err != nil {
		return "", fmt.Errorf("reading state file: %w", err)
	}
	var doc document
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", fmt.Errorf("decoding state file: %w", err)
	}
	return doc.ID, nil
}

// Save atomically writes {"id":"<id>"} to path: it writes a temporary file in
// the same directory, fsyncs it, renames it over path and fsyncs the
// directory, so a crash leaves either the old or the new content.
func Save(path, id string) (err error) {
	path = filepath.Clean(path)
	dir := filepath.Dir(path)
	data, err := json.Marshal(document{ID: id})
	if err != nil {
		return fmt.Errorf("encoding state: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("creating temporary state file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err = tmp.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("writing temporary state file: %w", err)
	}
	if err = tmp.Sync(); err != nil {
		return fmt.Errorf("syncing temporary state file: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("closing temporary state file: %w", err)
	}
	if err = os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("renaming state file: %w", err)
	}
	syncDir(dir)
	return nil
}

// syncDir makes the rename durable. Failure is ignored: some filesystems do
// not support fsync on directories, and the rename has already happened.
func syncDir(dir string) {
	d, err := os.Open(filepath.Clean(dir))
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
