package gui

import (
	"context"
	"fmt"

	"github.com/vitus9988/psdns/internal/config"
	"github.com/vitus9988/psdns/internal/supervisor"
)

// AutostartState is the frontend view of OS login-item and boot preferences.
type AutostartState struct {
	Supported         bool   `json:"supported"`
	Enabled           bool   `json:"enabled"`
	BlockedByOS       bool   `json:"blockedByOs"`
	AutoProtectOnBoot bool   `json:"autoProtectOnBoot"`
	InitialMode       string `json:"initialMode"`
	NeedsAdminOnBoot  bool   `json:"needsAdminOnBoot"`
	Notice            string `json:"notice,omitempty"`
}

// ShouldStartHidden reports whether the window should start hidden in the tray.
// Only OS login autostart launches with auto-protect enabled start hidden;
// manual launches and autostart-without-auto-protect open visibly.
func (a *App) ShouldStartHidden() bool {
	return a.autostartLaunch && a.autoProtectEnabled()
}

// autoStartProtection brings up the strongest bypass preset after a login
// autostart. On any failure, partial listener failure, or system-proxy
// conflict/error, it reveals the hidden window so problems are never silent.
func (a *App) autoStartProtection(ctx context.Context) {
	defer a.autoStartWG.Done()
	if a.quitting.Load() || ctx.Err() != nil {
		return
	}
	mode := a.initialMode
	if !mode.Valid() {
		mode = supervisor.ModeRun
	}
	st, sysProxyProblem, err := a.startWithContext(ctx, string(mode))
	if a.quitting.Load() || ctx.Err() != nil {
		return
	}
	if err != nil {
		msg := "자동 실행 시 보호를 시작하지 못했어요: " + err.Error()
		a.notifyAutoStartProblem(msg)
		a.emitStatusChanged(st)
		if rctx := a.runtimeContext(); rctx != nil {
			a.revealWindow(rctx)
		}
		return
	}
	a.emitStatusChanged(st)
	if hasFailedListener(st) || sysProxyProblem {
		if rctx := a.runtimeContext(); rctx != nil {
			a.revealWindow(rctx)
		}
	}
}

func (a *App) notifyAutoStartProblem(msg string) {
	a.ctxMu.Lock()
	ready := a.uiReady
	ctx := a.ctx
	if !ready {
		a.appendStartupNoticeLocked(msg)
	}
	a.ctxMu.Unlock()
	if ctx != nil {
		wailsEventsEmit(ctx, "autostart:error", msg)
	}
}

// GetAutostart reports OS login-item status and boot auto-protect preferences.
func (a *App) GetAutostart() AutostartState {
	initialMode := a.initialMode
	if !initialMode.Valid() {
		initialMode = supervisor.ModeProxy
	}
	cfg := config.Default()
	if a.sup != nil {
		cfg = a.sup.Config()
	}
	out := AutostartState{
		Supported:         autostartSupported(),
		AutoProtectOnBoot: a.autoProtectEnabled(),
		InitialMode:       string(initialMode),
		NeedsAdminOnBoot:  needsPrivHelper(supervisor.ModeRun, cfg),
	}
	if !out.Supported {
		return out
	}
	st, err := autostartStatus()
	if err != nil {
		out.Notice = err.Error()
		return out
	}
	out.Enabled = st.Enabled
	out.BlockedByOS = st.BlockedByOS
	out.Notice = st.Notice
	return out
}

// SetAutostart enables or disables OS login-item registration. Unlike
// SetConfig, this is allowed while protection is running because it never
// mutates live proxy/DNS listeners.
func (a *App) SetAutostart(enabled bool) (AutostartState, error) {
	var err error
	if enabled {
		err = autostartEnable()
	} else {
		err = autostartDisable()
	}
	return a.GetAutostart(), err
}

// SetAutoProtectOnBoot controls whether an OS login autostart launch starts
// hidden in the tray and immediately enables the strongest protection preset.
func (a *App) SetAutoProtectOnBoot(enabled bool) (AutostartState, error) {
	a.prefsMu.Lock()
	v := enabled
	a.prefs.AutoProtectOnBoot = &v
	snapshot := a.prefs
	a.prefsMu.Unlock()

	if err := savePrefs(snapshot); err != nil {
		return a.GetAutostart(), fmt.Errorf("시작 설정을 저장하지 못했어요: %v", err)
	}
	return a.GetAutostart(), nil
}

func (a *App) autoProtectEnabled() bool {
	a.prefsMu.Lock()
	defer a.prefsMu.Unlock()
	return a.prefs.autoProtect()
}
