//go:build windows

package autostart

import (
	"testing"

	"golang.org/x/sys/windows/registry"
)

func useScratchAutostartKeys(t *testing.T) {
	t.Helper()
	const (
		base         = `Software\psdns-autostart-test`
		runPath      = base + `\Run`
		approvedPath = base + `\StartupApproved\Run`
	)
	prevRun, prevApp := runKeyPath, startupApprovedKeyPath
	runKeyPath = runPath
	startupApprovedKeyPath = approvedPath
	t.Cleanup(func() {
		runKeyPath = prevRun
		startupApprovedKeyPath = prevApp
		_ = registry.DeleteKey(registry.CURRENT_USER, approvedPath)
		_ = registry.DeleteKey(registry.CURRENT_USER, base+`\StartupApproved`)
		_ = registry.DeleteKey(registry.CURRENT_USER, runPath)
		_ = registry.DeleteKey(registry.CURRENT_USER, base)
	})
}

func TestWindowsEnableStatusBlockedAndDisable(t *testing.T) {
	useScratchAutostartKeys(t)
	exe := createFakeExe(t, "psdns-gui.exe")
	prevExe, prevEval := osExecutable, evalSymlinks
	osExecutable = func() (string, error) { return exe, nil }
	evalSymlinks = func(p string) (string, error) { return p, nil }
	t.Cleanup(func() { osExecutable, evalSymlinks = prevExe, prevEval })

	if !Supported() {
		t.Fatal("Windows must report Supported=true")
	}
	st, err := GetStatus()
	if err != nil || !st.Supported || st.Enabled {
		t.Fatalf("initial GetStatus = (%+v, %v), want disabled", st, err)
	}

	if err := Enable(); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	st, err = GetStatus()
	if err != nil || !st.Enabled || st.BlockedByOS || st.Executable != exe {
		t.Fatalf("enabled GetStatus = (%+v, %v), want enabled exe=%q", st, err, exe)
	}

	// Simulate Windows Task Manager marking psdns as Disabled (odd first byte).
	ak, _, err := registry.CreateKey(registry.CURRENT_USER, startupApprovedKeyPath, registry.SET_VALUE)
	if err != nil {
		t.Fatalf("CreateKey StartupApproved: %v", err)
	}
	if err := ak.SetBinaryValue(windowsValueName, []byte{0x03, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}); err != nil {
		_ = ak.Close()
		t.Fatalf("SetBinaryValue: %v", err)
	}
	_ = ak.Close()

	st, err = GetStatus()
	if err != nil || st.Enabled || !st.BlockedByOS || st.Notice == "" {
		t.Fatalf("blocked GetStatus = (%+v, %v), want BlockedByOS=true with notice", st, err)
	}

	// Re-enabling in-app must clear the stale Task Manager disable record.
	if err := Enable(); err != nil {
		t.Fatalf("re-Enable: %v", err)
	}
	st, err = GetStatus()
	if err != nil || !st.Enabled || st.BlockedByOS {
		t.Fatalf("re-enabled GetStatus = (%+v, %v), want active", st, err)
	}

	if err := Disable(); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	st, err = GetStatus()
	if err != nil || st.Enabled {
		t.Fatalf("after Disable GetStatus = (%+v, %v), want disabled", st, err)
	}
	if err := Disable(); err != nil {
		t.Fatalf("second Disable must be idempotent, got %v", err)
	}
}
