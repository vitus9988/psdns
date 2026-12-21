//go:build darwin

package autostart

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupDarwinEnv(t *testing.T) (home, exe string) {
	t.Helper()
	home = t.TempDir()
	exe = createFakeExe(t, "psdns-gui")

	prevHome, prevExe, prevEval := userHomeDir, osExecutable, evalSymlinks
	prevLaunchctl := runLaunchctl
	userHomeDir = func() (string, error) { return home, nil }
	osExecutable = func() (string, error) { return exe, nil }
	evalSymlinks = func(p string) (string, error) { return p, nil }
	runLaunchctl = func(int) ([]byte, error) { return []byte("disabled services = {\n}\n"), nil }
	t.Cleanup(func() {
		userHomeDir, osExecutable, evalSymlinks = prevHome, prevExe, prevEval
		runLaunchctl = prevLaunchctl
	})
	return home, exe
}

func TestDarwinEnableStatusSyncDisable(t *testing.T) {
	home, exe := setupDarwinEnv(t)

	if !Supported() {
		t.Fatal("darwin with valid home must be supported")
	}
	st, err := GetStatus()
	if err != nil || !st.Supported || st.Enabled {
		t.Fatalf("initial GetStatus = (%+v, %v), want supported & disabled", st, err)
	}

	if err := Enable(); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	plist := filepath.Join(home, "Library", "LaunchAgents", macOSLabel+".plist")
	data, err := os.ReadFile(plist)
	if err != nil {
		t.Fatalf("plist missing: %v", err)
	}
	if !strings.Contains(string(data), "<key>AbandonProcessGroup</key>") {
		t.Fatalf("plist missing AbandonProcessGroup:\n%s", string(data))
	}

	st, err = GetStatus()
	if err != nil || !st.Enabled || st.BlockedByOS || st.Executable != exe {
		t.Fatalf("enabled GetStatus = (%+v, %v), want enabled exe=%q", st, err, exe)
	}

	// Simulate user moving psdns.app -> Sync updates the plist.
	movedExe := createFakeExe(t, "psdns-gui-moved")
	osExecutable = func() (string, error) { return movedExe, nil }
	updated, err := Sync()
	if err != nil || !updated {
		t.Fatalf("Sync after move = (%v, %v), want (true, nil)", updated, err)
	}
	st, err = GetStatus()
	if err != nil || !st.Enabled || st.Executable != movedExe {
		t.Fatalf("after Sync GetStatus = (%+v, %v), want exe=%q", st, err, movedExe)
	}

	// Simulate macOS System Settings disabling the login item externally.
	runLaunchctl = func(int) ([]byte, error) {
		return []byte("disabled services = {\n\t\"" + macOSLabel + "\" => disabled\n}\n"), nil
	}
	st, err = GetStatus()
	if err != nil || st.Enabled || !st.BlockedByOS || st.Notice == "" {
		t.Fatalf("blocked GetStatus = (%+v, %v), want BlockedByOS=true with notice", st, err)
	}

	// Disable removes plist cleanly and is idempotent.
	if err := Disable(); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if _, err := os.Stat(plist); !os.IsNotExist(err) {
		t.Fatalf("plist should be removed, stat err = %v", err)
	}
	if err := Disable(); err != nil {
		t.Fatalf("second Disable must be idempotent, got %v", err)
	}
}
