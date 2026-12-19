package docker

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
)

// verified is a container confirmed at Version while running ImageID.
type verified struct {
	Version string `json:"version"`
	ImageID string `json:"imageID"`
}

// loadVerified treats a missing, unreadable or old-format file as empty.
func loadVerified(path string) map[string]verified {
	m := map[string]verified{}
	if path == "" {
		return m
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("read confirmed-version cache failed; starting empty",
				slog.String("path", path), slog.Any("err", err))
		}
		return m
	}
	if err := json.Unmarshal(data, &m); err != nil {
		slog.Warn("confirmed-version cache is corrupt; starting empty",
			slog.String("path", path), slog.Any("err", err))
		return map[string]verified{}
	}
	return m
}

// saveVerified writes via temp file and rename so a crash can't truncate the cache.
func saveVerified(path string, snapshot map[string]verified) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
