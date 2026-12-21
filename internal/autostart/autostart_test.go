package autostart

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func createFakeExe(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte("bin"), 0o755); err != nil {
		t.Fatalf("write fake exe: %v", err)
	}
	return p
}

func swapOSSeams(t *testing.T) {
	t.Helper()
	prevSup, prevStat, prevEn, prevDis := osSupported, osStatus, osEnable, osDisable
	prevExe, prevEval, prevStatFile := osExecutable, evalSymlinks, statFile
	t.Cleanup(func() {
		osSupported, osStatus, osEnable, osDisable = prevSup, prevStat, prevEn, prevDis
		osExecutable, evalSymlinks, statFile = prevExe, prevEval, prevStatFile
	})
}

func TestLaunchFlagHelpers(t *testing.T) {
	if !HasLaunchFlag([]string{"--foo", LaunchFlag}) {
		t.Error("HasLaunchFlag must detect LaunchFlag")
	}
	if HasLaunchFlag([]string{"--foo"}) {
		t.Error("HasLaunchFlag must return false when absent")
	}
	if got := StripLaunchFlag([]string{"--a", LaunchFlag, "--b", LaunchFlag}); !slices.Equal(got, []string{"--a", "--b"}) {
		t.Fatalf("StripLaunchFlag = %v, want [--a --b]", got)
	}
	if got := StripLaunchFlag(nil); got != nil {
		t.Fatalf("StripLaunchFlag(nil) = %v, want nil", got)
	}
}

func TestUnsupportedPlatformNoOps(t *testing.T) {
	swapOSSeams(t)
	osSupported = func() bool { return false }

	if Supported() {
		t.Fatal("Supported() must reflect osSupported")
	}
	st, err := GetStatus()
	if err != nil || st.Supported || st.Enabled {
		t.Fatalf("GetStatus() = (%+v, %v), want unsupported", st, err)
	}
	if err := Enable(); err == nil {
		t.Fatal("Enable() must error when unsupported")
	}
	if err := Disable(); err != nil {
		t.Fatalf("Disable() must be a no-op when unsupported, got %v", err)
	}
	if updated, err := Sync(); err != nil || updated {
		t.Fatalf("Sync() = (%v, %v), want (false, nil)", updated, err)
	}
}

func TestEnableRefusesAppTranslocationAndInvalidExe(t *testing.T) {
	swapOSSeams(t)
	osSupported = func() bool { return true }
	enabledCalled := false
	osEnable = func(string) error { enabledCalled = true; return nil }

	// AppTranslocation path must be refused before osEnable is called.
	osExecutable = func() (string, error) {
		return "/private/var/folders/x/AppTranslocation/UUID/d/psdns.app/Contents/MacOS/psdns-gui", nil
	}
	evalSymlinks = func(p string) (string, error) { return p, nil }
	err := Enable()
	if err == nil || !strings.Contains(err.Error(), "격리") {
		t.Fatalf("AppTranslocation Enable err = %v, want Korean quarantine guidance", err)
	}
	if enabledCalled {
		t.Fatal("osEnable must not run for AppTranslocation path")
	}

	// os.Executable failure must propagate cleanly.
	osExecutable = func() (string, error) { return "", errors.New("boom") }
	if err := Enable(); err == nil {
		t.Fatal("Enable must fail when osExecutable fails")
	}

	// Directory instead of regular file must be rejected.
	dir := t.TempDir()
	osExecutable = func() (string, error) { return dir, nil }
	if err := Enable(); err == nil {
		t.Fatal("Enable must reject a directory path")
	}
}

func TestEnableDisableAndSyncFlow(t *testing.T) {
	swapOSSeams(t)
	exeA := createFakeExe(t, "psdns-gui-a")
	exeB := createFakeExe(t, "psdns-gui-b")

	osSupported = func() bool { return true }
	evalSymlinks = func(p string) (string, error) { return p, nil }

	var registered string
	blocked := false
	osEnable = func(p string) error { registered = p; blocked = false; return nil }
	osDisable = func() error { registered = ""; blocked = false; return nil }
	osStatus = func() (Status, error) {
		return Status{
			Supported:   true,
			Enabled:     registered != "" && !blocked,
			BlockedByOS: blocked,
			Executable:  registered,
		}, nil
	}

	osExecutable = func() (string, error) { return exeA, nil }
	if err := Enable(); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if registered != exeA {
		t.Fatalf("registered = %q, want %q", registered, exeA)
	}

	// Same path -> Sync is a no-op.
	if updated, err := Sync(); err != nil || updated {
		t.Fatalf("Sync same path = (%v, %v), want (false, nil)", updated, err)
	}

	// Moved app -> Sync updates registration to exeB.
	osExecutable = func() (string, error) { return exeB, nil }
	if updated, err := Sync(); err != nil || !updated {
		t.Fatalf("Sync moved path = (%v, %v), want (true, nil)", updated, err)
	}
	if registered != exeB {
		t.Fatalf("after Sync registered = %q, want %q", registered, exeB)
	}

	// Ephemeral go-build binary must NOT overwrite real installed registration.
	goBuildDir := filepath.Join(t.TempDir(), "go-build12345")
	if err := os.MkdirAll(goBuildDir, 0o755); err != nil {
		t.Fatalf("mkdir go-build: %v", err)
	}
	goBuildExe := filepath.Join(goBuildDir, "psdns-gui")
	if err := os.WriteFile(goBuildExe, []byte("tmp"), 0o755); err != nil {
		t.Fatalf("write go-build exe: %v", err)
	}
	osExecutable = func() (string, error) { return goBuildExe, nil }
	if updated, err := Sync(); err != nil || updated {
		t.Fatalf("Sync go-build = (%v, %v), want (false, nil)", updated, err)
	}
	if registered != exeB {
		t.Fatalf("go-build Sync clobbered registered=%q, want %q", registered, exeB)
	}

	// Externally blocked entry must not be overwritten silently by Sync.
	blocked = true
	osExecutable = func() (string, error) { return exeA, nil }
	if updated, err := Sync(); err != nil || updated {
		t.Fatalf("Sync blocked = (%v, %v), want (false, nil)", updated, err)
	}

	// Disable clears registration and Sync becomes a no-op.
	if err := Disable(); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if updated, err := Sync(); err != nil || updated {
		t.Fatalf("Sync disabled = (%v, %v), want (false, nil)", updated, err)
	}
}
