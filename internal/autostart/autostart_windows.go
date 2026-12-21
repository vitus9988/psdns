//go:build windows

package autostart

import (
	"errors"
	"fmt"

	"golang.org/x/sys/windows/registry"
)

const windowsValueName = "psdns"

// Registry subkeys under HKCU. Vars (not consts) so unit tests can redirect to
// scratch keys without touching the user's or CI runner's real login items.
var (
	runKeyPath             = `Software\Microsoft\Windows\CurrentVersion\Run`
	startupApprovedKeyPath = `Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run`
)

func supported() bool { return true }

func status() (Status, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKeyPath, registry.QUERY_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return Status{Supported: true, Enabled: false}, nil
		}
		return Status{Supported: true}, fmt.Errorf("자동 실행 레지스트리를 읽지 못했어요: %w", err)
	}
	defer func() { _ = k.Close() }()

	val, _, err := k.GetStringValue(windowsValueName)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return Status{Supported: true, Enabled: false}, nil
		}
		return Status{Supported: true}, fmt.Errorf("자동 실행 값을 읽지 못했어요: %w", err)
	}
	exe := parseWindowsRunExec(val)
	if exe == "" {
		return Status{Supported: true, Enabled: false}, nil
	}

	if isTaskManagerDisabled() {
		return Status{
			Supported:   true,
			Enabled:     false,
			BlockedByOS: true,
			Executable:  exe,
			Notice:      "Windows 작업 관리자(시작 앱)에서 psdns 가 '사용 안 함'으로 되어 있어요. 스위치를 다시 켜거나 작업 관리자에서 허용해 주세요.",
		}, nil
	}
	return Status{Supported: true, Enabled: true, Executable: exe}, nil
}

func enable(exePath string) error {
	val, err := formatWindowsRunValue(exePath)
	if err != nil {
		return err
	}
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKeyPath, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("자동 실행 레지스트리를 열지 못했어요: %w", err)
	}
	defer func() { _ = k.Close() }()

	if err := k.SetStringValue(windowsValueName, val); err != nil {
		return fmt.Errorf("자동 실행을 등록하지 못했어요: %w", err)
	}
	// Clear any prior Task Manager "Disabled" override so toggling ON in-app
	// takes effect at the next login.
	clearStartupApproved()
	return nil
}

func disable() error {
	if err := deleteRegistryValue(runKeyPath, windowsValueName); err != nil {
		return fmt.Errorf("자동 실행 등록을 해제하지 못했어요: %w", err)
	}
	_ = deleteRegistryValue(startupApprovedKeyPath, windowsValueName)
	return nil
}

func isTaskManagerDisabled() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, startupApprovedKeyPath, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer func() { _ = k.Close() }()
	b, _, err := k.GetBinaryValue(windowsValueName)
	if err != nil {
		return false
	}
	return isWindowsStartupApprovedDisabled(b)
}

func clearStartupApproved() {
	if !isTaskManagerDisabled() {
		return
	}
	_ = deleteRegistryValue(startupApprovedKeyPath, windowsValueName)
}

func deleteRegistryValue(subkey, name string) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, subkey, registry.SET_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = k.Close() }()
	if err := k.DeleteValue(name); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	return nil
}
