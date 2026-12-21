package gui

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vitus9988/psdns/internal/autostart"
	"github.com/vitus9988/psdns/internal/config"
	"github.com/vitus9988/psdns/internal/privhelper"
	"github.com/vitus9988/psdns/internal/supervisor"
	"github.com/vitus9988/psdns/internal/sysproxy"
	"github.com/wailsapp/wails/v2/pkg/options"
)

// recordEvents swaps the wails event seam for a recorder so tests can assert
// which UI events a path emitted, without a live Wails runtime.
func recordEvents(t *testing.T) *[]string {
	t.Helper()
	var events []string
	prev := wailsEventsEmit
	wailsEventsEmit = func(_ context.Context, name string, _ ...interface{}) {
		events = append(events, name)
	}
	t.Cleanup(func() { wailsEventsEmit = prev })
	return &events
}

// TestBeforeCloseHidesToTray covers the hide path: with no quit in flight, the
// window's X must be intercepted and the window hidden instead of closed.
func TestBeforeCloseHidesToTray(t *testing.T) {
	hidden := false
	prev := wailsWindowHide
	wailsWindowHide = func(context.Context) { hidden = true }
	t.Cleanup(func() { wailsWindowHide = prev })

	a := &App{}
	if !a.BeforeClose(context.Background()) {
		t.Fatal("BeforeClose must prevent the close and hide to the tray")
	}
	if !hidden {
		t.Fatal("BeforeClose must hide the window")
	}
}

// TestWindowRevealPaths covers OnSecondInstance and showWindow with a stored
// runtime context: both must run the full reveal sequence.
func TestWindowRevealPaths(t *testing.T) {
	var calls []string
	prevWShow, prevUnmin, prevShow := wailsWindowShow, wailsWindowUnminimise, wailsShow
	wailsWindowShow = func(context.Context) { calls = append(calls, "windowShow") }
	wailsWindowUnminimise = func(context.Context) { calls = append(calls, "unminimise") }
	wailsShow = func(context.Context) { calls = append(calls, "show") }
	t.Cleanup(func() {
		wailsWindowShow, wailsWindowUnminimise, wailsShow = prevWShow, prevUnmin, prevShow
	})

	// Both paths must run the full reveal sequence, WindowShow first: after a
	// hide-to-tray (BeforeClose → WindowHide) a relaunch (OnSecondInstance) must
	// undo the hide, not just Unminimise+Show, or the window never comes back.
	full := []string{"windowShow", "unminimise", "show"}

	a := &App{}
	a.setRuntimeContext(context.Background())
	a.OnSecondInstance(options.SecondInstanceData{})
	if !slices.Equal(calls, full) {
		t.Fatalf("OnSecondInstance calls = %v, want %v", calls, full)
	}

	calls = nil
	a.showWindow()
	if !slices.Equal(calls, full) {
		t.Fatalf("showWindow calls = %v, want %v", calls, full)
	}
}

// TestEmitSysProxyWithContext covers the emitting branch of emitSysProxy.
func TestEmitSysProxyWithContext(t *testing.T) {
	events := recordEvents(t)
	a := &App{}
	a.setRuntimeContext(context.Background())
	a.emitSysProxy("applied", "ok")
	if want := []string{"sysproxy:applied"}; !slices.Equal(*events, want) {
		t.Fatalf("events = %v, want %v", *events, want)
	}
}

// TestQuitClosesViaRuntime covers Quit's final step: with a live runtime
// context, the app must be told to quit and the event-loop wake hook must run.
func TestQuitClosesViaRuntime(t *testing.T) {
	redirectConfigDir(t)
	quitCalled := false
	wakeCalled := false
	prevQuit := wailsQuit
	prevWake := wakeAppLoop
	wailsQuit = func(context.Context) { quitCalled = true }
	wakeAppLoop = func() { wakeCalled = true }
	t.Cleanup(func() {
		wailsQuit = prevQuit
		wakeAppLoop = prevWake
	})

	a := NewApp("t")
	a.setRuntimeContext(context.Background())
	a.Quit()
	if !quitCalled {
		t.Fatal("Quit must close the app through the runtime")
	}
	if !wakeCalled {
		t.Fatal("Quit must nudge the platform event loop after runtime.Quit")
	}
}

// TestMaybeApplySystemProxyUnsupported covers the unsupported-platform early
// return: nothing is applied and nothing is owed.
func TestMaybeApplySystemProxyUnsupported(t *testing.T) {
	prev := sysproxySupported
	sysproxySupported = func() bool { return false }
	t.Cleanup(func() { sysproxySupported = prev })

	a := NewApp("t") // SetSystemProxy is on by default
	a.maybeApplySystemProxy(newHTTPUpState())
	if a.sysproxyOn {
		t.Fatal("must not owe a restore on an unsupported platform")
	}
}

// TestStartStopAppliesAndRestoresSystemProxy drives the full Start→apply→Stop→
// restore sequence through the seams: an apply failure still owes a restore
// (the backup is written before the OS is touched), a successful apply emits
// the applied toast, and Stop restores exactly once.
func TestStartStopAppliesAndRestoresSystemProxy(t *testing.T) {
	redirectConfigDir(t)
	events := recordEvents(t)
	prevSup, prevApply, prevRestore, prevCur := sysproxySupported, sysproxyApply, sysproxyRestore, sysproxyCurrent
	t.Cleanup(func() {
		sysproxySupported, sysproxyApply, sysproxyRestore, sysproxyCurrent = prevSup, prevApply, prevRestore, prevCur
	})
	sysproxySupported = func() bool { return true }
	// No conflicting local proxy, so the apply path proceeds (and stays hermetic —
	// the default would shell out to the OS to read the real proxy state).
	sysproxyCurrent = func() (sysproxy.DetectedProxy, error) { return sysproxy.DetectedProxy{}, nil }
	restored, disabled := 0, 0
	sysproxyRestore = func() (bool, error) { restored++; return true, nil }
	prevDisable := sysproxyDisable
	sysproxyDisable = func() error { disabled++; return nil }
	t.Cleanup(func() { sysproxyDisable = prevDisable })

	newApp := func(t *testing.T) *App {
		a := NewApp("t")
		a.setRuntimeContext(context.Background())
		u := a.GetConfig() // SetSystemProxy stays on (the default)
		u.ProxyListen, u.SocksListen = "127.0.0.1:0", "127.0.0.1:0"
		if _, err := a.SetConfig(u); err != nil {
			t.Fatalf("SetConfig: %v", err)
		}
		return a
	}

	// Apply fails → the error toast is emitted and the restore is still owed.
	sysproxyApply = func(sysproxy.Settings) (bool, error) { return true, errors.New("refused") }
	a := newApp(t)
	if _, err := a.Start("proxy"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !a.sysproxyOn {
		t.Fatal("a failed apply must still owe a restore")
	}
	if !slices.Contains(*events, "sysproxy:error") {
		t.Fatalf("want sysproxy:error toast, got %v", *events)
	}
	if _, err := a.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if a.sysproxyOn || restored != 1 {
		t.Fatalf("Stop must restore exactly once (restored=%d, owed=%v)", restored, a.sysproxyOn)
	}

	// Apply succeeds → the applied toast is emitted, Stop restores again.
	*events = nil
	sysproxyApply = func(sysproxy.Settings) (bool, error) { return true, nil }
	b := newApp(t)
	if _, err := b.Start("proxy"); err != nil {
		t.Fatalf("Start#2: %v", err)
	}
	if !slices.Contains(*events, "sysproxy:applied") {
		t.Fatalf("want sysproxy:applied toast, got %v", *events)
	}
	if _, err := b.Stop(); err != nil {
		t.Fatalf("Stop#2: %v", err)
	}
	if !slices.Contains(*events, "sysproxy:restored") || restored != 2 {
		t.Fatalf("want sysproxy:restored toast (restored=%d), got %v", restored, *events)
	}

	// Apply gives up before touching the OS (snapshot failed) → nothing is owed.
	// If sysproxyOn stayed set, Stop would find no backup and fall through to
	// DisableApplied, switching off a proxy the user had and we never changed.
	*events = nil
	sysproxyApply = func(sysproxy.Settings) (bool, error) { return false, errors.New("capture failed") }
	c := newApp(t)
	if _, err := c.Start("proxy"); err != nil {
		t.Fatalf("Start#3: %v", err)
	}
	if c.sysproxyOn {
		t.Fatal("an untouched apply must not owe a restore")
	}
	if !slices.Contains(*events, "sysproxy:error") {
		t.Fatalf("want sysproxy:error toast, got %v", *events)
	}
	if _, err := c.Stop(); err != nil {
		t.Fatalf("Stop#3: %v", err)
	}
	if restored != 2 || disabled != 0 {
		t.Fatalf("Stop must not restore or disable (restored=%d, disabled=%d)", restored, disabled)
	}
}

// swapConflictSeams stubs the system-proxy seams for the conflict-guard tests:
// supported, hermetic apply/restore recorders, a canned Current, and a canned
// liveness probe. It returns the applied flag's address.
func swapConflictSeams(t *testing.T, cur sysproxy.DetectedProxy, alive bool) (applied *bool) {
	t.Helper()
	prevSup, prevApply, prevRestore, prevCur, prevAlive :=
		sysproxySupported, sysproxyApply, sysproxyRestore, sysproxyCurrent, sysproxyAlive
	t.Cleanup(func() {
		sysproxySupported, sysproxyApply, sysproxyRestore, sysproxyCurrent, sysproxyAlive =
			prevSup, prevApply, prevRestore, prevCur, prevAlive
	})
	sysproxySupported = func() bool { return true }
	var did bool
	sysproxyApply = func(sysproxy.Settings) (bool, error) { did = true; return true, nil }
	sysproxyRestore = func() (bool, error) { return true, nil }
	sysproxyCurrent = func() (sysproxy.DetectedProxy, error) { return cur, nil }
	sysproxyAlive = func(string, int, time.Duration) bool { return alive }
	return &did
}

// startConflictApp brings up a proxy-mode App on ephemeral ports with the
// system-proxy auto-set left on (the default).
func startConflictApp(t *testing.T) *App {
	t.Helper()
	a := NewApp("t")
	a.setRuntimeContext(context.Background())
	u := a.GetConfig() // SetSystemProxy stays on (the default)
	u.ProxyListen, u.SocksListen = "127.0.0.1:0", "127.0.0.1:0"
	if _, err := a.SetConfig(u); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}
	if _, err := a.Start("proxy"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _, _ = a.Stop() })
	return a
}

// TestStartSkipsSystemProxyOnConflict covers the AdGuard-conflict guard: when the
// OS already routes web traffic through a *different, live* loopback proxy,
// psdns must not overwrite it — Apply is never called, no restore is owed, and a
// conflict toast tells the user why.
func TestStartSkipsSystemProxyOnConflict(t *testing.T) {
	redirectConfigDir(t)
	events := recordEvents(t)
	// Another local filtering proxy (e.g. AdGuard on 127.0.0.1:3128) is set and alive.
	applied := swapConflictSeams(t, sysproxy.DetectedProxy{Enabled: true, Host: "127.0.0.1", Port: 3128}, true)

	a := startConflictApp(t)

	if *applied {
		t.Fatal("must not overwrite an existing live local proxy")
	}
	if a.sysproxyOn {
		t.Fatal("a skipped apply must not owe a restore")
	}
	if !slices.Contains(*events, "sysproxy:conflict") {
		t.Fatalf("want sysproxy:conflict toast, got %v", *events)
	}
}

// TestStartTakesOverDeadLoopbackProxy covers the leftover branch: a conflicting
// loopback entry that nothing is listening on is the remnant of a crashed run,
// so the auto-set proceeds instead of skipping.
func TestStartTakesOverDeadLoopbackProxy(t *testing.T) {
	redirectConfigDir(t)
	events := recordEvents(t)
	// The OS proxy points at 127.0.0.1:8080 but nothing answers there.
	applied := swapConflictSeams(t, sysproxy.DetectedProxy{Enabled: true, Host: "127.0.0.1", Port: 8080}, false)

	a := startConflictApp(t)

	if !*applied {
		t.Fatal("a dead loopback leftover must be taken over")
	}
	if !a.sysproxyOn {
		t.Fatal("a take-over must owe a restore")
	}
	if slices.Contains(*events, "sysproxy:conflict") {
		t.Fatalf("no conflict toast expected for a dead leftover, got %v", *events)
	}
	if !slices.Contains(*events, "sysproxy:applied") {
		t.Fatalf("want sysproxy:applied toast, got %v", *events)
	}
}

// TestProbeNotCalledWithoutConflict pins the probe's cost to the conflict path:
// with no conflicting proxy detected there must be no liveness dial at all.
func TestProbeNotCalledWithoutConflict(t *testing.T) {
	redirectConfigDir(t)
	recordEvents(t)
	applied := swapConflictSeams(t, sysproxy.DetectedProxy{}, false)
	sysproxyAlive = func(string, int, time.Duration) bool {
		t.Error("liveness probe must not run without a detected conflict")
		return false
	}

	a := startConflictApp(t)
	if !a.sysproxyOn {
		t.Fatal("apply must proceed without a conflict")
	}
	if !*applied {
		t.Fatal("apply must have been called")
	}
}

// TestRestoreSystemProxyFailureKeepsOwed covers the restore-failure branch: the
// flag must stay set so a later call retries.
func TestRestoreSystemProxyFailureKeepsOwed(t *testing.T) {
	events := recordEvents(t)
	prev := sysproxyRestore
	sysproxyRestore = func() (bool, error) { return false, errors.New("boom") }
	t.Cleanup(func() { sysproxyRestore = prev })

	a := &App{sysproxyOn: true}
	a.setRuntimeContext(context.Background())
	a.restoreSystemProxy()
	if !a.sysproxyOn {
		t.Fatal("a failed restore must keep the flag set for a retry")
	}
	if !slices.Contains(*events, "sysproxy:error") {
		t.Fatalf("want sysproxy:error toast, got %v", *events)
	}
}

// TestRestoreFallsBackToDisableWhenBackupGone covers the missing-snapshot
// branch: we applied but the backup is gone, so Restore has nothing to put back.
// Reporting success there is what used to leave the OS pointed at a dying
// listener with no recovery data; instead the proxy must be switched off.
func TestRestoreFallsBackToDisableWhenBackupGone(t *testing.T) {
	events := recordEvents(t)
	prevRestore, prevDisable := sysproxyRestore, sysproxyDisable
	disabled := 0
	sysproxyRestore = func() (bool, error) { return false, nil }
	sysproxyDisable = func() error { disabled++; return nil }
	t.Cleanup(func() { sysproxyRestore, sysproxyDisable = prevRestore, prevDisable })

	a := &App{sysproxyOn: true}
	a.setRuntimeContext(context.Background())
	a.restoreSystemProxy()

	if disabled != 1 {
		t.Fatalf("disable ran %d times, want 1", disabled)
	}
	if a.sysproxyOn {
		t.Fatal("the proxy is off now, so nothing is owed")
	}
	if !slices.Contains(*events, "sysproxy:restored") {
		t.Fatalf("want sysproxy:restored, got %v", *events)
	}
}

// TestRestoreFallbackFailureKeepsOwed: if even the disable fails, the flag stays
// set (so Shutdown retries) and the user is told to fix it by hand.
func TestRestoreFallbackFailureKeepsOwed(t *testing.T) {
	events := recordEvents(t)
	prevRestore, prevDisable := sysproxyRestore, sysproxyDisable
	sysproxyRestore = func() (bool, error) { return false, nil }
	sysproxyDisable = func() error { return errors.New("no rights") }
	t.Cleanup(func() { sysproxyRestore, sysproxyDisable = prevRestore, prevDisable })

	a := &App{sysproxyOn: true}
	a.setRuntimeContext(context.Background())
	a.restoreSystemProxy()

	if !a.sysproxyOn {
		t.Fatal("a failed fallback must keep the flag set for a retry")
	}
	if !slices.Contains(*events, "sysproxy:error") {
		t.Fatalf("want sysproxy:error, got %v", *events)
	}
}

// TestRestoreSkipsDisableWhenNothingApplied: the fallback must never fire when
// this session never applied — that would switch off a proxy we do not own.
func TestRestoreSkipsDisableWhenNothingApplied(t *testing.T) {
	prevRestore, prevDisable := sysproxyRestore, sysproxyDisable
	calls := 0
	sysproxyRestore = func() (bool, error) { calls++; return false, nil }
	sysproxyDisable = func() error { calls++; return nil }
	t.Cleanup(func() { sysproxyRestore, sysproxyDisable = prevRestore, prevDisable })

	a := &App{} // sysproxyOn false: we never applied
	a.restoreSystemProxy()
	if calls != 0 {
		t.Fatalf("restore/disable must not run when nothing was applied, got %d calls", calls)
	}
}

// TestStartupLogsStaleCleanupFailure covers Startup's stale-cleanup error
// branch: the failure is logged and startup continues.
func TestStartupLogsStaleCleanupFailure(t *testing.T) {
	redirectConfigDir(t)
	prev := sysproxyRecoverStale
	sysproxyRecoverStale = func() (bool, error) { return false, errors.New("corrupt backup") }
	t.Cleanup(func() { sysproxyRecoverStale = prev })

	a := NewApp("t")
	a.updater = stubErrChecker()
	a.Startup(context.Background())
	// The failure must reach the user: at Startup the frontend has not subscribed
	// yet, so it is parked for init to collect (and handed out exactly once).
	notice := a.StartupNotice()
	if notice == "" {
		t.Fatal("a failed stale cleanup must leave a notice for the UI")
	}
	if again := a.StartupNotice(); again != "" {
		t.Fatalf("notice must be shown once, got %q on the second read", again)
	}
	a.trayEnd = func() {} // never run the real external-loop end hook
	a.Shutdown(context.Background())
}

// TestStartupLeavesNoNoticeOnCleanStart: the common case (nothing stale) must not
// raise a banner.
func TestStartupLeavesNoNoticeOnCleanStart(t *testing.T) {
	redirectConfigDir(t)
	useTempLock(t)
	prev := sysproxyRecoverStale
	sysproxyRecoverStale = func() (bool, error) { return false, nil }
	t.Cleanup(func() { sysproxyRecoverStale = prev })

	a := NewApp("t")
	a.updater = stubErrChecker()
	a.Startup(context.Background())
	if n := a.StartupNotice(); n != "" {
		t.Fatalf("clean start must raise no notice, got %q", n)
	}
	a.trayEnd = func() {}
	a.Shutdown(context.Background())
}

// TestApplyUpdateEmitsProgress covers the progress-event emit: the StageStart
// callback fires before the (failing) network fetch.
func TestApplyUpdateEmitsProgress(t *testing.T) {
	events := recordEvents(t)
	a := &App{updater: stubErrChecker()}
	a.setRuntimeContext(context.Background())
	if err := a.ApplyUpdate(); err == nil {
		t.Fatal("ApplyUpdate must surface the failing fetch")
	}
	if !slices.Contains(*events, "update:progress") {
		t.Fatalf("want an update:progress event before the fetch, got %v", *events)
	}
}

// TestStopTraySystrayQuit covers the Windows-shaped teardown: with no
// external-loop end hook, stopTray must go through systray.Quit.
func TestStopTraySystrayQuit(t *testing.T) {
	called := false
	prev := systrayQuit
	systrayQuit = func() { called = true }
	t.Cleanup(func() { systrayQuit = prev })

	a := &App{} // trayEnd nil, as on Windows
	a.stopTray()
	if !called {
		t.Fatal("stopTray must call systray.Quit when no end hook is set")
	}
}

// TestApplyTrayIconUsesPlatformFormat covers applyTrayIcon: .ico on Windows,
// .png elsewhere.
func TestApplyTrayIconUsesPlatformFormat(t *testing.T) {
	var got []byte
	prev := systraySetIcon
	systraySetIcon = func(b []byte) { got = b }
	t.Cleanup(func() { systraySetIcon = prev })

	applyTrayIcon()
	want := trayPNG
	if runtime.GOOS == "windows" {
		want = trayICO
	}
	if !bytes.Equal(got, want) {
		t.Fatal("applyTrayIcon must pass the platform-appropriate icon bytes")
	}
}

// newHTTPUpState builds a settled state with a live HTTP listener, the shape
// maybeApplySystemProxy acts on.
func newHTTPUpState() supervisor.State {
	return supervisor.State{
		Running: true,
		Listeners: []supervisor.Listener{
			{Kind: supervisor.KindHTTP, Addr: "127.0.0.1:8080", Up: true},
		},
	}
}

// TestProxyBypassAppliedAndPersisted covers the per-site exception list: the
// hosts reach the OS bypass list (with their subdomains) on Start, and survive
// a relaunch via the saved file.
func TestProxyBypassAppliedAndPersisted(t *testing.T) {
	redirectConfigDir(t)
	recordEvents(t)
	applied := swapConflictSeams(t, sysproxy.DetectedProxy{}, false)
	var got sysproxy.Settings
	sysproxyApply = func(s sysproxy.Settings) (bool, error) { *applied = true; got = s; return true, nil }

	a := NewApp("t")
	a.setRuntimeContext(context.Background())
	u := a.GetConfig()
	u.ProxyListen, u.SocksListen = "127.0.0.1:0", "127.0.0.1:0"
	u.ProxyBypass = "https://www.Bank.co.kr/login"
	if _, err := a.SetConfig(u); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}
	if _, err := a.Start("proxy"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _, _ = a.Stop() })
	if !*applied || !slices.Contains(got.Bypass, "www.bank.co.kr") || !slices.Contains(got.Bypass, "*.www.bank.co.kr") {
		t.Fatalf("exception not in the applied bypass list: %v", got.Bypass)
	}

	if b := NewApp("t").GetConfig().ProxyBypass; b != "www.bank.co.kr" {
		t.Fatalf("relaunch loaded %q, want the saved exception", b)
	}
	// Clearing the list removes the saved file.
	_, _ = a.Stop()
	u.ProxyBypass = ""
	if _, err := a.SetConfig(u); err != nil {
		t.Fatalf("SetConfig(clear): %v", err)
	}
	if b := NewApp("t").GetConfig().ProxyBypass; b != "" {
		t.Fatalf("relaunch after clearing loaded %q, want none", b)
	}
}

func swapAutostartSeams(t *testing.T) {
	t.Helper()
	prevSup, prevStat, prevEn, prevDis, prevSync :=
		autostartSupported, autostartStatus, autostartEnable, autostartDisable, autostartSync
	t.Cleanup(func() {
		autostartSupported, autostartStatus, autostartEnable, autostartDisable, autostartSync =
			prevSup, prevStat, prevEn, prevDis, prevSync
	})
}

func TestAutostartLaunchSelectsStrongestPreset(t *testing.T) {
	redirectConfigDir(t)
	swapAutostartSeams(t)
	autostartSupported = func() bool { return true }
	autostartStatus = func() (autostart.Status, error) { return autostart.Status{Supported: true}, nil }

	// Manual launch keeps config.Default() unchanged (proxy + split).
	manual := NewApp("t")
	if manual.ShouldStartHidden() {
		t.Fatal("manual launch must never start hidden")
	}
	if got := manual.GetConfig(); got.Frag != string(config.FragSplit) || !got.SetSystemProxy {
		t.Fatalf("manual config = %+v, want frag=split setSystemProxy=true", got)
	}
	if got := manual.GetAutostart(); got.InitialMode != string(supervisor.ModeProxy) {
		t.Fatalf("manual InitialMode = %q, want proxy", got.InitialMode)
	}

	// OS autostart launch automatically selects the strongest preset:
	// ModeRun ("둘 다") + FragTLSRecord ("강력") + SetSystemProxy=true.
	auto := NewAppWithOptions("t", Options{AutostartLaunch: true})
	if !auto.ShouldStartHidden() {
		t.Fatal("autostart launch with default autoProtectOnBoot=true must start hidden")
	}
	if got := auto.GetConfig(); got.Frag != string(config.FragTLSRecord) || !got.SetSystemProxy {
		t.Fatalf("autostart config = %+v, want frag=tls-record setSystemProxy=true", got)
	}
	if got := auto.GetAutostart(); got.InitialMode != string(supervisor.ModeRun) {
		t.Fatalf("autostart InitialMode = %q, want run", got.InitialMode)
	}

	// Turning off autoProtectOnBoot keeps strongest preset but opens window visibly.
	if _, err := auto.SetAutoProtectOnBoot(false); err != nil {
		t.Fatalf("SetAutoProtectOnBoot(false): %v", err)
	}
	autoVisible := NewAppWithOptions("t", Options{AutostartLaunch: true})
	if autoVisible.ShouldStartHidden() {
		t.Fatal("autostart with autoProtectOnBoot=false must open visibly")
	}
	if got := autoVisible.GetConfig(); got.Frag != string(config.FragTLSRecord) {
		t.Fatalf("autostart visible config frag = %q, want tls-record", got.Frag)
	}
}

func TestSetAutostartAllowedWhileRunning(t *testing.T) {
	redirectConfigDir(t)
	recordEvents(t)
	swapConflictSeams(t, sysproxy.DetectedProxy{}, false)
	swapAutostartSeams(t)

	enabled := false
	autostartSupported = func() bool { return true }
	autostartStatus = func() (autostart.Status, error) {
		return autostart.Status{Supported: true, Enabled: enabled}, nil
	}
	autostartEnable = func() error { enabled = true; return nil }
	autostartDisable = func() error { enabled = false; return nil }

	a := startConflictApp(t) // running == true

	st, err := a.SetAutostart(true)
	if err != nil || !st.Enabled {
		t.Fatalf("SetAutostart(true) while running = (%+v, %v), want enabled", st, err)
	}
	st, err = a.SetAutoProtectOnBoot(false)
	if err != nil || st.AutoProtectOnBoot {
		t.Fatalf("SetAutoProtectOnBoot(false) while running = (%+v, %v), want false", st, err)
	}
	st, err = a.SetAutostart(false)
	if err != nil || st.Enabled {
		t.Fatalf("SetAutostart(false) while running = (%+v, %v), want disabled", st, err)
	}

	// Failure propagates and leaves state reflecting OS reality.
	autostartEnable = func() error { return errors.New("격리 경로 오류") }
	st, err = a.SetAutostart(true)
	if err == nil || st.Enabled {
		t.Fatalf("failing SetAutostart(true) = (%+v, %v), want error & disabled", st, err)
	}
}

func TestAutoStartProtectionSuccessStaysHidden(t *testing.T) {
	redirectConfigDir(t)
	useTempLock(t)
	swapAutostartSeams(t)
	swapConflictSeams(t, sysproxy.DetectedProxy{}, false)

	var (
		mu       sync.Mutex
		events   []string
		order    []string
		revealed bool
	)
	prevEmit := wailsEventsEmit
	wailsEventsEmit = func(_ context.Context, name string, _ ...interface{}) {
		mu.Lock()
		events = append(events, name)
		mu.Unlock()
	}
	t.Cleanup(func() { wailsEventsEmit = prevEmit })

	prevWShow, prevUnmin, prevShow := wailsWindowShow, wailsWindowUnminimise, wailsShow
	wailsWindowShow = func(context.Context) { mu.Lock(); revealed = true; mu.Unlock() }
	wailsWindowUnminimise = func(context.Context) {}
	wailsShow = func(context.Context) {}
	t.Cleanup(func() { wailsWindowShow, wailsWindowUnminimise, wailsShow = prevWShow, prevUnmin, prevShow })

	prevRecover := sysproxyRecoverStale
	sysproxyRecoverStale = func() (bool, error) {
		mu.Lock()
		order = append(order, "recover")
		mu.Unlock()
		return false, nil
	}
	t.Cleanup(func() { sysproxyRecoverStale = prevRecover })

	autostartSync = func() (bool, error) {
		mu.Lock()
		order = append(order, "sync")
		mu.Unlock()
		return false, nil
	}
	prevPriv := privhelperSupported
	privhelperSupported = func() bool { return false }
	t.Cleanup(func() { privhelperSupported = prevPriv })

	a := NewAppWithOptions("t", Options{AutostartLaunch: true})
	a.updater = stubErrChecker()
	u := a.GetConfig()
	// Use ephemeral ports so DNS + HTTP + SOCKS all bind without admin rights.
	u.DNSListen, u.ProxyListen, u.SocksListen = "127.0.0.1:0", "127.0.0.1:0", "127.0.0.1:0"
	if _, err := a.SetConfig(u); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}

	a.Startup(context.Background())
	a.autoStartWG.Wait()
	defer func() {
		a.trayEnd = func() {}
		a.Shutdown(context.Background())
	}()

	st := a.GetStatus()
	if !st.Running || st.Mode != supervisor.ModeRun {
		t.Fatalf("status after autostart = %+v, want running in ModeRun", st)
	}
	if st.Config.Frag != config.FragTLSRecord {
		t.Fatalf("frag = %q, want tls-record", st.Config.Frag)
	}
	mu.Lock()
	gotRevealed := revealed
	gotEvents := append([]string(nil), events...)
	gotOrder := append([]string(nil), order...)
	mu.Unlock()

	if gotRevealed {
		t.Fatal("clean autostart must stay hidden in the tray")
	}
	if !slices.Contains(gotEvents, "status:changed") {
		t.Fatalf("want status:changed event, got %v", gotEvents)
	}
	if !slices.Equal(gotOrder, []string{"recover", "sync"}) {
		t.Fatalf("startup order = %v, want [recover sync]", gotOrder)
	}
}

func TestAutoStartProtectionRevealsWindowOnAuthCancel(t *testing.T) {
	redirectConfigDir(t)
	useTempLock(t)
	swapAutostartSeams(t)
	autostartSync = func() (bool, error) { return false, nil }

	var (
		mu       sync.Mutex
		revealed bool
	)
	prevWShow, prevUnmin, prevShow := wailsWindowShow, wailsWindowUnminimise, wailsShow
	wailsWindowShow = func(context.Context) { mu.Lock(); revealed = true; mu.Unlock() }
	wailsWindowUnminimise = func(context.Context) {}
	wailsShow = func(context.Context) {}
	t.Cleanup(func() { wailsWindowShow, wailsWindowUnminimise, wailsShow = prevWShow, prevUnmin, prevShow })

	prevEmit := wailsEventsEmit
	wailsEventsEmit = func(context.Context, string, ...interface{}) {}
	t.Cleanup(func() { wailsEventsEmit = prevEmit })

	prevRecover := sysproxyRecoverStale
	sysproxyRecoverStale = func() (bool, error) { return false, nil }
	t.Cleanup(func() { sysproxyRecoverStale = prevRecover })

	prevPrivSup, prevPrivStart := privhelperSupported, privhelperStart
	privhelperSupported = func() bool { return true }
	privhelperStart = func(context.Context) (privhelper.Session, error) { return nil, privhelper.ErrAuthCanceled }
	t.Cleanup(func() { privhelperSupported, privhelperStart = prevPrivSup, prevPrivStart })

	a := NewAppWithOptions("t", Options{AutostartLaunch: true})
	a.updater = stubErrChecker()
	a.Startup(context.Background())
	a.autoStartWG.Wait()
	defer func() {
		a.trayEnd = func() {}
		a.Shutdown(context.Background())
	}()

	if a.GetStatus().Running {
		t.Fatal("canceled auth must leave protection stopped")
	}
	mu.Lock()
	gotRevealed := revealed
	mu.Unlock()
	if !gotRevealed {
		t.Fatal("failed autostart must reveal the hidden window")
	}
	if notice := a.StartupNotice(); !strings.Contains(notice, "취소") {
		t.Fatalf("StartupNotice = %q, want cancel guidance", notice)
	}
}

func TestAutoStartProtectionRevealsWindowOnConflict(t *testing.T) {
	redirectConfigDir(t)
	useTempLock(t)
	swapAutostartSeams(t)
	autostartSync = func() (bool, error) { return false, nil }
	swapConflictSeams(t, sysproxy.DetectedProxy{Enabled: true, Host: "127.0.0.1", Port: 3128}, true)

	var (
		mu       sync.Mutex
		revealed bool
	)
	prevWShow, prevUnmin, prevShow := wailsWindowShow, wailsWindowUnminimise, wailsShow
	wailsWindowShow = func(context.Context) { mu.Lock(); revealed = true; mu.Unlock() }
	wailsWindowUnminimise = func(context.Context) {}
	wailsShow = func(context.Context) {}
	t.Cleanup(func() { wailsWindowShow, wailsWindowUnminimise, wailsShow = prevWShow, prevUnmin, prevShow })

	prevEmit := wailsEventsEmit
	wailsEventsEmit = func(context.Context, string, ...interface{}) {}
	t.Cleanup(func() { wailsEventsEmit = prevEmit })

	prevRecover := sysproxyRecoverStale
	sysproxyRecoverStale = func() (bool, error) { return false, nil }
	t.Cleanup(func() { sysproxyRecoverStale = prevRecover })

	prevPriv := privhelperSupported
	privhelperSupported = func() bool { return false }
	t.Cleanup(func() { privhelperSupported = prevPriv })

	a := NewAppWithOptions("t", Options{AutostartLaunch: true})
	a.updater = stubErrChecker()
	u := a.GetConfig()
	u.DNSListen, u.ProxyListen, u.SocksListen = "127.0.0.1:0", "127.0.0.1:0", "127.0.0.1:0"
	if _, err := a.SetConfig(u); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}

	a.Startup(context.Background())
	a.autoStartWG.Wait()
	defer func() {
		a.trayEnd = func() {}
		a.Shutdown(context.Background())
	}()

	mu.Lock()
	gotRevealed := revealed
	mu.Unlock()
	if !gotRevealed {
		t.Fatal("system-proxy conflict during autostart must reveal the hidden window")
	}
	if notice := a.StartupNotice(); !strings.Contains(notice, "127.0.0.1:3128") {
		t.Fatalf("StartupNotice = %q, want parked conflict message", notice)
	}
}

func TestRelaunchArgsStripsAutostartFlag(t *testing.T) {
	got := relaunchArgs(42, []string{autostart.LaunchFlag, "--keep"})
	if slices.Contains(got, autostart.LaunchFlag) {
		t.Fatalf("relaunchArgs must strip %s, got %v", autostart.LaunchFlag, got)
	}
	if !slices.Contains(got, "--keep") {
		t.Fatalf("relaunchArgs must keep unrelated args, got %v", got)
	}
}
