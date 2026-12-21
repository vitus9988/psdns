//go:build linux

package autostart

import (
	"os"
	"path/filepath"
	"testing"
)

func setupLinuxEnv(t *testing.T) (cfgDir, exe string) {
	t.Helper()
	cfgDir = t.TempDir()
	exe = createFakeExe(t, "psdns-gui")

	t.Setenv("DISPLAY", ":0")
	prevCfg, prevExe, prevEval := userConfigDir, osExecutable, evalSymlinks
	userConfigDir = func() (string, error) { return cfgDir, nil }
	osExecutable = func() (string, error) { return exe, nil }
	evalSymlinks = func(p string) (string, error) { return p, nil }
	t.Cleanup(func() { userConfigDir, osExecutable, evalSymlinks = prevCfg, prevExe, prevEval })
	return cfgDir, exe
}

func TestLinuxEnableStatusSyncDisable(t *testing.T) {
	cfgDir, exe := setupLinuxEnv(t)

	if !Supported() {
		t.Fatal("Linux with DISPLAY and config dir must be supported")
	}
	st, err := GetStatus()
	if err != nil || !st.Supported || st.Enabled {
		t.Fatalf("initial GetStatus = (%+v, %v), want disabled", st, err)
	}

	if err := Enable(); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	desktop := filepath.Join(cfgDir, "autostart", linuxDesktopFile)
	if _, err := os.Stat(desktop); err != nil {
		t.Fatalf("desktop file missing: %v", err)
	}

	st, err = GetStatus()
	if err != nil || !st.Enabled || st.BlockedByOS || st.Executable != exe {
		t.Fatalf("enabled GetStatus = (%+v, %v), want enabled exe=%q", st, err, exe)
	}

	// Simulate user disabling via GNOME Tweaks (X-GNOME-Autostart-enabled=false).
	disabledContent := "[Desktop Entry]\nType=Application\nExec=\"" + exe + "\" --autostart\nX-GNOME-Autostart-enabled=false\n"
	if err := os.WriteFile(desktop, []byte(disabledContent), 0o644); err != nil {
		t.Fatalf("write disabled desktop: %v", err)
	}
	st, err = GetStatus()
	if err != nil || st.Enabled || !st.BlockedByOS || st.Notice == "" {
		t.Fatalf("blocked GetStatus = (%+v, %v), want BlockedByOS=true with notice", st, err)
	}

	// Re-enabling restores active file.
	if err := Enable(); err != nil {
		t.Fatalf("re-Enable: %v", err)
	}
	if err := Disable(); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if _, err := os.Stat(desktop); !os.IsNotExist(err) {
		t.Fatalf("desktop file should be removed, stat err = %v", err)
	}
	if err := Disable(); err != nil {
		t.Fatalf("second Disable must be idempotent, got %v", err)
	}
}

func TestLinuxUnsupportedHeadless(t *testing.T) {
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	if Supported() {
		t.Fatal("headless Linux session must report Supported=false")
	}
}
