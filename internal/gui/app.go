// Package gui is the Wails-bound control surface for the psdns desktop app. The
// App struct's exported methods are callable from the frontend as
// window.go.gui.App.*. All real work lives in internal/supervisor (start/stop)
// and internal/selfupdate (update); this layer only marshals to/from the UI.
package gui

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/vitus9988/psdns/internal/autostart"
	"github.com/vitus9988/psdns/internal/config"
	"github.com/vitus9988/psdns/internal/privhelper"
	"github.com/vitus9988/psdns/internal/selfupdate"
	"github.com/vitus9988/psdns/internal/supervisor"
	"github.com/vitus9988/psdns/internal/sysproxy"
	"github.com/wailsapp/wails/v2/pkg/options"
	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

const (
	// settleDelay is how long Start waits before reading status, so an immediate
	// bind failure (e.g. :53 without privilege) is reflected in the response.
	settleDelay = 150 * time.Millisecond
	// restartDelay gives the freshly launched copy a moment to come up before
	// this process quits after an update.
	restartDelay = 400 * time.Millisecond
	// updateCheckTimeout bounds both the silent startup update check and the
	// manual "업데이트 확인" check.
	updateCheckTimeout = 20 * time.Second
	// applyTimeout bounds a full ApplyUpdate (metadata + checksums + archive
	// download + extract + replace). It is generous because the archive is a few
	// MB and the user may be on a slow link — the old bound was the shared HTTP
	// client's 15s, which could abort a legitimate multi-MB download mid-stream.
	applyTimeout = 5 * time.Minute
	// privAuthTimeout gives the user ample time to complete the macOS Touch ID
	// or administrator password prompt when starting ModeRun/ModeResolve on :53.
	privAuthTimeout = 2 * time.Minute
)

// Test seams: production code calls these package vars, which unit tests swap
// for fakes — the real implementations either mutate the OS web proxy
// (sysproxy.*) or log.Fatal without a live Wails runtime context (wruntime.*),
// so neither can run under `go test`. Defaults are the real implementations.
var (
	sysproxySupported      = sysproxy.Supported
	sysproxyApply          = sysproxy.Apply
	sysproxyApplyWithOps   = sysproxy.ApplyWithOps
	sysproxyRestore        = sysproxy.Restore
	sysproxyRestoreWithOps = sysproxy.RestoreWithOps
	sysproxyDisable        = sysproxy.DisableApplied
	sysproxyDisableWithOps = sysproxy.DisableWithOps
	sysproxyRecoverStale   = sysproxy.RecoverStale
	sysproxyCurrent        = sysproxy.Current
	sysproxyAlive          = sysproxy.Alive
	privhelperSupported    = privhelper.Supported
	privhelperStart        = privhelper.Start
	autostartSupported     = autostart.Supported
	autostartStatus        = autostart.GetStatus
	autostartEnable        = autostart.Enable
	autostartDisable       = autostart.Disable
	autostartSync          = autostart.Sync
	wailsEventsEmit        = wruntime.EventsEmit
	wailsWindowHide        = wruntime.WindowHide
	wailsWindowShow        = wruntime.WindowShow
	wailsWindowUnminimise  = wruntime.WindowUnminimise
	wailsShow              = wruntime.Show
	wailsQuit              = wruntime.Quit
	wakeAppLoop            = platformWakeAppLoop
)

// Options configures GUI startup behavior (such as an OS login autostart).
type Options struct {
	// AutostartLaunch is true when cmd/psdns-gui was launched with
	// autostart.LaunchFlag (--autostart) by the OS login manager.
	AutostartLaunch bool
}

// App is the object bound to the Wails frontend.
type App struct {
	version string
	sup     *supervisor.Supervisor
	updater *selfupdate.Checker

	autostartLaunch bool
	initialMode     supervisor.Mode
	prefsMu         sync.Mutex
	prefs           userPrefs

	ctxMu sync.Mutex
	ctx   context.Context
	// bgCancel cancels the in-flight startup update check so Shutdown can stop
	// it rather than let it run (and emit) against a torn-down context.
	bgCancel context.CancelFunc
	// autoStartCancel cancels any in-flight boot-time auto-protection start
	// (including a pending macOS privilege prompt) when quitting.
	autoStartCancel context.CancelFunc
	autoStartWG     sync.WaitGroup
	// startupNotice holds a message raised before the frontend could listen for
	// events; the UI collects it via StartupNotice during init. uiReady turns
	// true once StartupNotice is collected. Both guarded by ctxMu.
	startupNotice string
	uiReady       bool

	// windowRevealed records that the window has been explicitly shown (by user
	// relaunch, tray click, or an auto-start error) so Linux DomReady will not
	// re-hide it.
	windowRevealed atomic.Bool

	// quitting distinguishes a real quit (tray "종료하기" / the in-app button,
	// which route through Quit) from the window's close button: BeforeClose
	// hides the window unless a quit is already in flight.
	quitting atomic.Bool
	// trayEnd tears the tray icon down on macOS/Linux (the external-loop end
	// hook); set by startTray, consumed by stopTray. Nil on Windows, which runs
	// systray.Run and tears down via systray.Quit instead.
	trayEnd func()
	// sysproxyMu serializes the apply/restore sequence and guards sysproxyOn, so a
	// quick Start/Stop pair (Wails may dispatch bound calls on separate goroutines)
	// cannot interleave the backup capture/write/restore/delete on the shared file.
	sysproxyMu sync.Mutex
	// sysproxyOn is true while this app has the OS web proxy pointed at us, so a
	// restore is a no-op unless we changed it. It is set before Apply touches the
	// OS, so even a partial apply failure is still undone by this session's Stop.
	sysproxyOn bool
	// privSess is the active macOS root helper session for privileged DNS (:53)
	// and elevated networksetup calls. Nil on Windows/Linux and in ModeProxy.
	// Guarded by sysproxyMu so Start/Stop/Quit/Shutdown never interleave.
	privSess privhelper.Session

	// instanceLock is the held single-instance lock file (see instancelock.go);
	// nil when the guard was skipped. secondInstance records that this process
	// lost the guard, so Start refuses even if the exit is stubbed out.
	instanceLock   *os.File
	secondInstance atomic.Bool
	// signalOnce keeps the SIGINT/SIGTERM handler to one installation, since
	// Startup is the only caller but tests exercise it directly too.
	signalOnce sync.Once
}

// NewApp builds the App with default manual-launch options. version is the GUI
// build version shown in the UI.
func NewApp(version string) *App {
	return NewAppWithOptions(version, Options{})
}

// NewAppWithOptions builds the App with explicit launch options. When launched
// by OS autostart (--autostart), it automatically selects the strongest bypass
// preset (proxy + local DNS + TLS-record fragmentation + system proxy) while
// leaving manual launches and config.Default() untouched.
func NewAppWithOptions(version string, opts Options) *App {
	cfg := config.Default()
	cfg.ProxyBypass = loadBypass()
	prefs := loadPrefs()
	initialMode := supervisor.ModeProxy
	if opts.AutostartLaunch {
		initialMode = supervisor.ModeRun
		cfg.Frag = config.FragTLSRecord
		cfg.SetSystemProxy = true
	}
	return &App{
		version:         version,
		sup:             supervisor.New(cfg),
		autostartLaunch: opts.AutostartLaunch,
		initialMode:     initialMode,
		prefs:           prefs,
		// No fixed Client.Timeout: it would cap the whole request including the
		// archive body read, which can legitimately exceed it on a slow link.
		// Each call sets its own context deadline instead (updateCheckTimeout for
		// checks, applyTimeout for ApplyUpdate); the transport timeouts below still
		// catch a dead connection or a server that never sends headers.
		updater: selfupdate.NewChecker(&http.Client{
			Transport: &http.Transport{
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: 15 * time.Second,
			},
		}),
	}
}

// Version returns the GUI build version.
func (a *App) Version() string { return a.version }

// GetStatus returns the current runtime status.
func (a *App) GetStatus() supervisor.State { return a.sup.Status() }

// DomReady is wired to options.App.OnDomReady. On Linux, Wails v2.12 runs
// gtk_widget_show_all after StartHidden's Hide(), so hide once more if the
// window is still meant to stay in the tray.
func (a *App) DomReady(ctx context.Context) {
	if runtime.GOOS == "linux" && a.ShouldStartHidden() && !a.windowRevealed.Load() {
		wailsWindowHide(ctx)
	}
}

// Startup is wired to options.App.OnStartup: it captures the Wails runtime
// context and starts a one-shot background update check.
func (a *App) Startup(ctx context.Context) {
	a.setRuntimeContext(ctx)
	// Before anything else, and specifically before RecoverStale: a duplicate
	// launch that got past Wails's own SingleInstanceLock (see instancelock.go)
	// must not clean up "stale" state that a live instance still owns, and must
	// not go on to fight it for :53.
	if !a.acquireInstanceLock() {
		a.secondInstance.Store(true)
		a.refuseSecondInstance()
		return
	}
	a.installSignalHandler()
	a.startTray()
	// A previous run may have crashed or been force-killed with the OS proxy
	// still pointed at us; clean that up first so a fresh Start snapshots the
	// real prior state. No-op on a clean start (no backup left behind). Under
	// sysproxyMu so it cannot interleave with an early Start's apply on the
	// shared backup file.
	a.sysproxyMu.Lock()
	_, err := sysproxyRecoverStale()
	a.sysproxyMu.Unlock()
	if err != nil {
		log.Printf("gui: stale system-proxy cleanup failed: %v", err)
		// A failure here means a previous run's OS proxy may still be in place —
		// the user's network may be routed through a proxy that no longer exists.
		// Park it for the frontend to pick up rather than emitting: at Startup the
		// frontend has not yet subscribed, so an event would be lost.
		a.setStartupNotice("이전 실행이 남긴 시스템 프록시 설정을 정리하지 못했어요. " +
			"인터넷이 안 되면 OS 네트워크 설정에서 프록시를 꺼 주세요.")
		if a.ShouldStartHidden() {
			a.revealWindow(ctx)
		}
	}
	// Refresh an existing login-item registration if the user moved the app to
	// a new folder. Must run after instanceLock (never from a duplicate) and is
	// a no-op when autostart is off.
	if updated, err := autostartSync(); err != nil {
		log.Printf("gui: autostart path sync failed: %v", err)
	} else if updated {
		log.Print("gui: refreshed autostart executable path")
	}
	// Auto-start protection only AFTER RecoverStale has completed synchronously
	// so a crashed prior session's proxy backup is always cleaned up first.
	if a.autostartLaunch && a.autoProtectEnabled() {
		asCtx, asCancel := context.WithCancel(context.Background())
		a.setAutoStartCancel(asCancel)
		a.autoStartWG.Add(1)
		go a.autoStartProtection(asCtx)
	}
	bgCtx, cancel := context.WithTimeout(context.Background(), updateCheckTimeout)
	a.setBackgroundCancel(cancel)
	go a.backgroundCheck(bgCtx)
}

// BeforeClose is wired to OnBeforeClose. Returning true cancels the close, so
// the window's X button hides to the tray and the servers keep running. A real
// quit (via Quit) sets quitting first, so this lets that one through.
func (a *App) BeforeClose(ctx context.Context) (prevent bool) {
	if !a.shouldPreventClose() {
		return false
	}
	wailsWindowHide(ctx)
	return true
}

// shouldPreventClose reports whether a window-close should be intercepted
// (hidden to the tray) rather than allowed to quit. It is the Wails-free core
// of BeforeClose, kept separate so the decision can be unit-tested. A real quit
// routes through Quit, which sets quitting first.
func (a *App) shouldPreventClose() bool {
	return !a.quitting.Load()
}

// Shutdown is wired to OnShutdown: stop the in-flight update check, tear down
// the tray and any running servers, and drop the runtime context so a late
// background goroutine cannot emit against it.
func (a *App) Shutdown(ctx context.Context) {
	a.cancelAutoStart()
	a.autoStartWG.Wait()
	a.cancelBackgroundCheck()
	// Restore the OS proxy, stop servers, and shut down any macOS privileged
	// helper on every real exit (tray quit, window close, normal OnShutdown).
	// A force-kill skips this; the helper's kqueue watchdog and the next
	// Startup's RecoverStale cover that.
	a.teardownServers()
	a.stopTray()
	a.releaseInstanceLock()
	a.clearRuntimeContext()
}

// OnSecondInstance brings the existing window to the front when the user
// launches the app again (wired to SingleInstanceLock).
func (a *App) OnSecondInstance(_ options.SecondInstanceData) {
	if ctx := a.runtimeContext(); ctx != nil {
		a.revealWindow(ctx)
	}
}

// revealWindow brings the window back after a hide-to-tray or a minimise. All
// three calls are needed and must run together: WindowShow undoes the
// BeforeClose WindowHide, WindowUnminimise undoes a minimise, and Show raises
// and focuses it — a window hidden by WindowHide will not reappear on
// Unminimise+Show alone. Shared by the tray click (showWindow) and
// OnSecondInstance so neither path can drift from the full sequence.
func (a *App) revealWindow(ctx context.Context) {
	a.windowRevealed.Store(true)
	wailsWindowShow(ctx)
	wailsWindowUnminimise(ctx)
	wailsShow(ctx)
}

// StartupNotice returns a message about something that went wrong before the UI
// existed (currently: stale system-proxy cleanup failed), and clears it so it is
// shown once. The frontend polls this during init instead of listening for an
// event, because Startup runs before the frontend subscribes and an event there
// would go nowhere.
func (a *App) StartupNotice() string {
	a.ctxMu.Lock()
	defer a.ctxMu.Unlock()
	a.uiReady = true
	n := a.startupNotice
	a.startupNotice = ""
	return n
}

func (a *App) setStartupNotice(msg string) {
	a.ctxMu.Lock()
	a.appendStartupNoticeLocked(msg)
	a.ctxMu.Unlock()
}

// appendStartupNoticeLocked appends msg to startupNotice without duplicates.
// Caller must hold a.ctxMu.
func (a *App) appendStartupNoticeLocked(msg string) {
	if msg == "" {
		return
	}
	if a.startupNotice == "" {
		a.startupNotice = msg
	} else if !strings.Contains(a.startupNotice, msg) {
		a.startupNotice += "\n" + msg
	}
}

func (a *App) emitStatusChanged(st supervisor.State) {
	if ctx := a.runtimeContext(); ctx != nil {
		wailsEventsEmit(ctx, "status:changed", st)
	}
}

// installSignalHandler arranges for a SIGINT/SIGTERM to restore the OS proxy and
// release the ports before the process dies. Wails installs no signal handler of
// its own, so without this a `kill`, a Ctrl-C on a terminal launch, or a Linux
// session logout killed the app with the OS web proxy still pointed at us —
// leaving the user's network settings changed until a later launch's
// RecoverStale. On Windows SIGTERM is never delivered to a GUI process; the
// delegate hook (macOS) and RecoverStale (everywhere) remain the backstops.
func (a *App) installSignalHandler() {
	a.signalOnce.Do(func() {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
		go a.awaitTerminationSignal(ch)
	})
}

// awaitTerminationSignal is installSignalHandler's body, split out so a test can
// deliver a signal without one. It runs on its own goroutine and never touches
// Wails, so it cannot interfere with the native main loop; the OS state is
// already put back by the time the process exits.
func (a *App) awaitTerminationSignal(ch <-chan os.Signal) {
	sig, ok := <-ch
	if !ok {
		return
	}
	log.Printf("gui: %v received, restoring system settings before exit", sig)
	a.shutdownForTermination()
	exitFn(0)
}

// shutdownForTermination undoes everything this process owes the OS when it is
// about to die without Wails's OnShutdown running: a macOS ⌘Q / Dock quit /
// logout (see tray_darwin.go — systray replaces Wails's app delegate, so those
// paths bypass OnShutdown entirely) or a SIGINT/SIGTERM. It is deliberately
// Wails-free and idempotent: sysproxyOn makes the restore run exactly once, and
// a second Stop just reports ErrNotRunning. quitting is set so a close event
// racing us cannot be turned into a hide-to-tray.
func (a *App) shutdownForTermination() {
	a.quitting.Store(true)
	a.cancelAutoStart()
	a.teardownServers()
	a.releaseInstanceLock()
}

// Quit stops servers and closes the app. Setting quitting first tells
// BeforeClose to allow the close instead of hiding to the tray.
func (a *App) Quit() {
	a.quitting.Store(true)
	a.cancelAutoStart()
	a.teardownServers()
	if ctx := a.runtimeContext(); ctx != nil {
		wailsQuit(ctx)
		wakeAppLoop()
	}
}

func (a *App) setRuntimeContext(ctx context.Context) {
	a.ctxMu.Lock()
	a.ctx = ctx
	a.ctxMu.Unlock()
}

func (a *App) clearRuntimeContext() {
	a.ctxMu.Lock()
	a.ctx = nil
	a.ctxMu.Unlock()
}

func (a *App) runtimeContext() context.Context {
	a.ctxMu.Lock()
	defer a.ctxMu.Unlock()
	return a.ctx
}

func (a *App) setBackgroundCancel(cancel context.CancelFunc) {
	a.ctxMu.Lock()
	a.bgCancel = cancel
	a.ctxMu.Unlock()
}

func (a *App) cancelBackgroundCheck() {
	a.ctxMu.Lock()
	cancel := a.bgCancel
	a.bgCancel = nil
	a.ctxMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (a *App) setAutoStartCancel(cancel context.CancelFunc) {
	a.ctxMu.Lock()
	a.autoStartCancel = cancel
	a.ctxMu.Unlock()
}

func (a *App) cancelAutoStart() {
	a.ctxMu.Lock()
	cancel := a.autoStartCancel
	a.autoStartCancel = nil
	a.ctxMu.Unlock()
	if cancel != nil {
		cancel()
	}
}
