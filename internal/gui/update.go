package gui

import (
	"context"
	"os"
	"os/exec"
	"time"

	"github.com/vitus9988/psdns/internal/autostart"
	"github.com/vitus9988/psdns/internal/relaunch"
	"github.com/vitus9988/psdns/internal/selfupdate"
)

func (a *App) backgroundCheck(ctx context.Context) {
	res, err := a.updater.Check(ctx, false)
	if err != nil || !res.Newer {
		return // offline, rate-limited, cancelled, or already up to date: stay quiet
	}
	if ctx := a.runtimeContext(); ctx != nil {
		wailsEventsEmit(ctx, "update:available", res)
	}
}

// CheckUpdate forces a fresh update check (the manual "업데이트 확인" button).
func (a *App) CheckUpdate() (selfupdate.CheckResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), updateCheckTimeout)
	defer cancel()
	return a.updater.Check(ctx, true)
}

// ApplyUpdate downloads, verifies, and installs the newest release, emitting
// "update:progress" events, then restarts the app.
func (a *App) ApplyUpdate() error {
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	err := a.updater.Apply(ctx, func(stage selfupdate.Stage, pct float64) {
		if ctx := a.runtimeContext(); ctx != nil {
			wailsEventsEmit(ctx, "update:progress", map[string]any{
				"stage": string(stage), "pct": pct,
			})
		}
	})
	if err != nil {
		return err
	}
	go a.restart()
	return nil
}

// relaunchArgs builds the post-update relaunch argv, stripping --autostart so
// a user-initiated update always reopens visibly instead of hiding to the tray.
func relaunchArgs(pid int, origArgs []string) []string {
	return relaunch.Args(pid, autostart.StripLaunchFlag(origArgs))
}

// restart launches a fresh copy of the (now-updated) executable and quits. If
// the relaunch cannot be started, it keeps this process alive and tells the UI
// instead of quitting into nothing — the replaced binary is already on disk, so
// the user can run it manually.
func (a *App) restart() {
	exe, err := os.Executable()
	if err == nil {
		cmd := exec.Command(exe, relaunchArgs(os.Getpid(), os.Args[1:])...)
		cmd.Stdout, cmd.Stderr, cmd.Stdin = os.Stdout, os.Stderr, os.Stdin
		err = cmd.Start()
	}
	if err != nil {
		if ctx := a.runtimeContext(); ctx != nil {
			wailsEventsEmit(ctx, "update:error",
				"업데이트는 적용됐지만 자동 재시작에 실패했어요. 앱을 직접 다시 실행해 주세요.")
		}
		return
	}
	time.Sleep(restartDelay)
	a.Quit()
}
