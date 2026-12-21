package gui

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrefsDefaultsAndRoundTrip(t *testing.T) {
	redirectConfigDir(t)

	// Missing file -> safe defaults (autoProtectOnBoot = true).
	p := loadPrefs()
	if !p.autoProtect() {
		t.Fatal("default autoProtect must be true")
	}

	// Persist false and reload.
	off := false
	p.AutoProtectOnBoot = &off
	if err := savePrefs(p); err != nil {
		t.Fatalf("savePrefs(false): %v", err)
	}
	reloaded := loadPrefs()
	if reloaded.autoProtect() {
		t.Fatal("reloaded autoProtect = true, want false")
	}

	// Persist true and reload.
	on := true
	reloaded.AutoProtectOnBoot = &on
	if err := savePrefs(reloaded); err != nil {
		t.Fatalf("savePrefs(true): %v", err)
	}
	if !loadPrefs().autoProtect() {
		t.Fatal("reloaded autoProtect = false, want true")
	}
}

func TestPrefsCorruptOrMinimalFileFallsBackToDefault(t *testing.T) {
	redirectConfigDir(t)

	path, err := prefsFile()
	if err != nil {
		t.Fatalf("prefsFile: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	// Corrupt JSON falls back safely without crashing.
	if err := os.WriteFile(path, []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("write corrupt: %v", err)
	}
	if !loadPrefs().autoProtect() {
		t.Fatal("corrupt prefs.json must fall back to default true")
	}

	// Minimal JSON with omitted autoProtectOnBoot keeps default true.
	if err := os.WriteFile(path, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatalf("write minimal: %v", err)
	}
	if !loadPrefs().autoProtect() {
		t.Fatal("omitted autoProtectOnBoot must default to true")
	}
}
