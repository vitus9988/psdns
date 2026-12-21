//go:build darwin

package autostart

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

const macOSLabel = "io.github.vitus9988.psdns"

// Test seams for darwin OS queries.
var (
	userHomeDir  = os.UserHomeDir
	getUID       = os.Getuid
	runLaunchctl = func(uid int) ([]byte, error) {
		return exec.Command("launchctl", "print-disabled", fmt.Sprintf("gui/%d", uid)).Output()
	}
)

func plistPath() (string, error) {
	home, err := userHomeDir()
	if err != nil || home == "" {
		if err == nil {
			err = errors.New("empty home directory")
		}
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", macOSLabel+".plist"), nil
}

func supported() bool {
	home, err := userHomeDir()
	return err == nil && home != ""
}

func status() (Status, error) {
	p, err := plistPath()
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
	exe, ok := parseDarwinPlistExec(data)
	if !ok {
		return Status{Supported: true, Enabled: false}, nil
	}
	if out, lerr := runLaunchctl(getUID()); lerr == nil {
		if disabled, found := parseLaunchctlDisabled(out, macOSLabel); found && disabled {
			return Status{
				Supported:   true,
				Enabled:     false,
				BlockedByOS: true,
				Executable:  exe,
				Notice:      "macOS 시스템 설정(일반 → 로그인 항목 및 확장 프로그램)에서 psdns 자동 실행이 꺼져 있어요. 거기서 다시 허용해 주세요.",
			}, nil
		}
	}
	return Status{Supported: true, Enabled: true, Executable: exe}, nil
}

func enable(exePath string) error {
	p, err := plistPath()
	if err != nil {
		return fmt.Errorf("자동 실행 설정 경로를 찾지 못했어요: %w", err)
	}
	data, err := renderDarwinPlist(macOSLabel, exePath)
	if err != nil {
		return err
	}
	// Do NOT call `launchctl bootstrap` here: RunAtLoad=true would immediately
	// spawn a duplicate psdns instance while this one is already running. macOS
	// loads ~/Library/LaunchAgents/*.plist automatically at the next GUI login.
	if err := writeFileAtomic(p, data, 0o644); err != nil {
		return fmt.Errorf("자동 실행 설정 파일을 저장하지 못했어요: %w", err)
	}
	return nil
}

func disable() error {
	p, err := plistPath()
	if err != nil {
		return fmt.Errorf("자동 실행 설정 경로를 찾지 못했어요: %w", err)
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("자동 실행 설정 파일을 삭제하지 못했어요: %w", err)
	}
	return nil
}
