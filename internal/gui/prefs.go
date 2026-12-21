package gui

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
)

const prefsVersion = 1

// userPrefs holds the minimal GUI-only startup preferences persisted across
// launches in <UserConfigDir>/psdns/prefs.json. Runtime network settings
// (DoH URL, timeouts, listen ports, manual mode/frag) are intentionally NOT
// persisted here so future updates can improve config.Default() freely.
type userPrefs struct {
	Version           int   `json:"version"`
	AutoProtectOnBoot *bool `json:"autoProtectOnBoot,omitempty"`
}

func defaultUserPrefs() userPrefs {
	on := true
	return userPrefs{
		Version:           prefsVersion,
		AutoProtectOnBoot: &on,
	}
}

func (p userPrefs) autoProtect() bool {
	if p.AutoProtectOnBoot == nil {
		return true
	}
	return *p.AutoProtectOnBoot
}

func prefsFile() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "psdns", "prefs.json"), nil
}

// loadPrefs reads saved startup preferences, falling back to safe defaults
// when the file is absent or corrupt.
func loadPrefs() userPrefs {
	p, err := prefsFile()
	if err != nil {
		return defaultUserPrefs()
	}
	b, err := os.ReadFile(p)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("gui: reading %s failed, using defaults: %v", p, err)
		}
		return defaultUserPrefs()
	}
	var prefs userPrefs
	if err := json.Unmarshal(b, &prefs); err != nil {
		log.Printf("gui: ignoring invalid %s: %v", p, err)
		return defaultUserPrefs()
	}
	if prefs.Version == 0 {
		prefs.Version = prefsVersion
	}
	if prefs.AutoProtectOnBoot == nil {
		on := true
		prefs.AutoProtectOnBoot = &on
	}
	return prefs
}

// savePrefs persists p atomically (temp file + rename) with 0600 permissions.
func savePrefs(p userPrefs) error {
	path, err := prefsFile()
	if err != nil {
		return err
	}
	p.Version = prefsVersion
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".prefs-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
