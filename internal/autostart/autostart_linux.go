//go:build linux

package autostart

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const linuxDesktopFile = "psdns.desktop"

// Test seam for Linux XDG config directory.
var userConfigDir = os.UserConfigDir

func hasGraphicalSession() bool {
	for _, v := range []string{"DISPLAY", "WAYLAND_DISPLAY", "DBUS_SESSION_BUS_ADDRESS"} {
		if os.Getenv(v) != "" {
			return true
		}
	}
	return false
}

func desktopPath() (string, error) {
	dir, err := userConfigDir()
	if err != nil || dir == "" {
		if err == nil {
			err = errors.New("empty user config directory")
		}
		return "", err
	}
	return filepath.Join(dir, "autostart", linuxDesktopFile), nil
}

func supported() bool {
	if !hasGraphicalSession() {
		return false
	}
	dir, err := userConfigDir()
	return err == nil && dir != ""
}

func status() (Status, error) {
	p, err := desktopPath()
	if err != nil {
		return Status{Supported: true}, fmt.Errorf("자동 실행 설정 경로를 찾지 못했어요: %w", err)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Status{Supported: true, Enabled: false}, nil
		}
		return Status{Supported: true}, fmt.Errorf("자동 실행 설정을 읽지 못했어요: %w", err)
	}
	exe, enabled := parseLinuxDesktop(data)
	if !enabled && exe != "" {
		return Status{
			Supported:   true,
			Enabled:     false,
			BlockedByOS: true,
			Executable:  exe,
			Notice:      "시스템 시작 프로그램 설정에서 psdns 자동 실행이 꺼져 있어요. 스위치를 다시 켜면 활성화돼요.",
		}, nil
	}
	return Status{Supported: true, Enabled: enabled, Executable: exe}, nil
}

func enable(exePath string) error {
	p, err := desktopPath()
	if err != nil {
		return fmt.Errorf("자동 실행 설정 경로를 찾지 못했어요: %w", err)
	}
	data, err := renderLinuxDesktop(exePath)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(p, data, 0o644); err != nil {
		return fmt.Errorf("자동 실행 설정 파일을 저장하지 못했어요: %w", err)
	}
	return nil
}

func disable() error {
	p, err := desktopPath()
	if err != nil {
		return fmt.Errorf("자동 실행 설정 경로를 찾지 못했어요: %w", err)
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("자동 실행 설정 파일을 삭제하지 못했어요: %w", err)
	}
	return nil
}
