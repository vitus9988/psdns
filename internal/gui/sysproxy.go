package gui

import (
	"fmt"
	"net"
	"strconv"

	"github.com/vitus9988/psdns/internal/supervisor"
	"github.com/vitus9988/psdns/internal/sysproxy"
)

// SystemProxySupported reports whether OS web-proxy automation is available on
// this platform, so the frontend can hide or disable the auto-set toggle where
// it can never take effect (unsupported OS, or Linux without a graphical session).
func (a *App) SystemProxySupported() bool { return sysproxySupported() }

// maybeApplySystemProxy points the OS web proxy at the live HTTP proxy when the
// user has the option enabled and an HTTP listener actually came up. Resolve mode
// has no HTTP listener, so it is naturally skipped. Failure is non-fatal —
// protection still works for apps pointed at the proxy by hand — so it only
// surfaces a banner/toast and reports problem=true so a hidden autostart launch
// knows to reveal the window.
func (a *App) maybeApplySystemProxy(st supervisor.State) (problem bool) {
	if !a.sup.Config().SetSystemProxy {
		return false
	}
	if !sysproxySupported() {
		return false // no OS automation on this platform; the UI hides the toggle, so stay silent
	}
	var httpAddr string
	for _, l := range st.Listeners {
		if l.Kind == supervisor.KindHTTP && l.Up {
			httpAddr = l.Addr // actual bound address, port fallback included
			break
		}
	}
	if httpAddr == "" {
		return false // resolve mode, or the HTTP listener failed to bind
	}
	s, err := sysproxy.FromAddr(httpAddr, sysproxy.BypassWith(a.sup.Config().ProxyBypass))
	if err != nil {
		return false
	}
	a.sysproxyMu.Lock()
	defer a.sysproxyMu.Unlock()
	// Guard the Start/Stop race: Wails may dispatch a Stop on another goroutine
	// during Start's settle delay. Stop takes sysproxyMu across its server
	// teardown, so if it already ran, the servers are down by now — applying would
	// point the OS proxy at a dead listener that this session would never restore
	// (Stop's restore already ran and found nothing owed). Re-check under the lock.
	if !a.sup.Status().Running {
		return false
	}
	// Don't silently clobber another local filtering proxy (e.g. AdGuard): if the
	// OS already routes web traffic through a *different* loopback proxy that is
	// actually accepting connections, applying would route around its filtering
	// (its ad-blocking would stop working while psdns is on), so warn and skip.
	// No backup is written and sysproxyOn stays false, so Stop/RecoverStale
	// remain no-ops (no dead-proxy risk). A dead loopback entry is not worth
	// protecting — it is the leftover of a crashed run (often our own, after a
	// port fallback moved us off its port) and is taken over; Apply's capture
	// hygiene keeps that dead state out of the backup. A detection error is
	// fail-open — Apply's own capture would surface the same failure. The user
	// can turn off that app or the auto-set toggle and set psdns by hand.
	if cur, derr := sysproxyCurrent(); derr == nil && cur.ConflictsWith(s.Host, s.Port) &&
		sysproxyAlive(cur.Host, cur.Port, sysproxy.ProbeTimeout) {
		a.emitSysProxy("conflict", fmt.Sprintf(
			"다른 로컬 프록시(%s)가 시스템 프록시로 설정돼 있어 자동 설정을 건너뛰었어요. "+
				"그 앱(예: AdGuard)을 끄거나, '시스템 프록시 자동 설정'을 끄고 아래 주소를 직접 넣어 주세요.",
			net.JoinHostPort(cur.Host, strconv.Itoa(cur.Port))))
		return true
	}
	// Mark the restore as owed before Apply touches the OS: Apply writes its
	// backup first, so a partial apply failure (e.g. macOS admin refusal mid-way)
	// must still be undone by this session's Stop/Shutdown, not left only for the
	// next launch's RecoverStale.
	a.sysproxyOn = true
	touched, err := a.applySysProxyLocked(s)
	if !touched {
		// Apply gave up before changing anything (it could not snapshot or save the
		// previous state), so this session owes no restore. Clearing the flag again
		// matters: with it set and no backup on disk, the restore path would fall
		// through to DisableApplied and switch off whatever proxy the user already
		// had — one we never touched.
		a.sysproxyOn = false
	}
	if err != nil {
		a.emitSysProxy("error", "시스템 프록시 자동 설정에 실패했어요. 아래 주소를 복사해 브라우저에 직접 넣어 주세요.")
		return true
	}
	a.emitSysProxy("applied", "시스템 프록시를 자동으로 맞췄어요")
	return false
}

// restoreSystemProxy puts the OS proxy back if we changed it. The mutex + flag
// make the Stop→Shutdown double call restore exactly once; on failure the flag
// stays set so a later call retries (and the on-disk backup lets the next launch
// recover as a final backstop).
func (a *App) restoreSystemProxy() {
	a.sysproxyMu.Lock()
	defer a.sysproxyMu.Unlock()
	a.restoreSystemProxyLocked()
}

// restoreSystemProxyLocked is the body of restoreSystemProxy; the caller must
// already hold sysproxyMu. Stop calls this directly so the restore and the
// server teardown stay in one critical section (see Stop).
func (a *App) restoreSystemProxyLocked() {
	if !a.sysproxyOn {
		return
	}
	restored, err := a.restoreSysProxyOpsLocked()
	if err != nil {
		a.emitSysProxy("error", "시스템 프록시를 원래대로 되돌리지 못했어요. 네트워크 설정을 확인해 주세요.")
		return
	}
	if !restored {
		// We applied (sysproxyOn) but the snapshot is gone — deleted as corrupt,
		// removed by a cleanup tool, or consumed by a duplicate instance. Treating
		// that as success is what used to leave the OS pointed at a listener that
		// is about to close, with no backup left for the next launch to recover
		// from, i.e. an internet outage the user has to fix by hand. We cannot
		// reproduce their previous setting, but we can stop routing through us.
		if derr := a.disableSysProxyOpsLocked(); derr != nil {
			a.emitSysProxy("error", "시스템 프록시 원복 정보가 사라져 자동 복원에 실패했어요. OS 설정에서 프록시를 직접 꺼 주세요.")
			return
		}
		a.sysproxyOn = false
		a.emitSysProxy("restored", "원복 정보가 사라져 시스템 프록시를 껐어요. 이전에 쓰던 프록시가 있었다면 다시 지정해 주세요.")
		return
	}
	a.sysproxyOn = false
	a.emitSysProxy("restored", "시스템 프록시를 원래대로 되돌렸어요")
}

func (a *App) applySysProxyLocked(s sysproxy.Settings) (bool, error) {
	if a.privSess != nil {
		return sysproxyApplyWithOps(s, a.privSess)
	}
	return sysproxyApply(s)
}

func (a *App) restoreSysProxyOpsLocked() (bool, error) {
	if a.privSess != nil {
		return sysproxyRestoreWithOps(a.privSess)
	}
	return sysproxyRestore()
}

func (a *App) disableSysProxyOpsLocked() error {
	if a.privSess != nil {
		return sysproxyDisableWithOps(a.privSess)
	}
	return sysproxyDisable()
}

// emitSysProxy sends a sysproxy:* event (a toast) to the frontend. No-op when the
// runtime context is gone (e.g. mid-shutdown). During a boot autostart before the
// UI has finished init, error/conflict messages are also parked in startupNotice
// so they cannot be lost before the frontend subscribes.
func (a *App) emitSysProxy(kind, msg string) {
	if a.autostartLaunch && (kind == "error" || kind == "conflict") {
		a.ctxMu.Lock()
		if !a.uiReady {
			a.appendStartupNoticeLocked(msg)
		}
		a.ctxMu.Unlock()
	}
	if ctx := a.runtimeContext(); ctx != nil {
		wailsEventsEmit(ctx, "sysproxy:"+kind, msg)
	}
}
