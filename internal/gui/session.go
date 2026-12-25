package gui

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/vitus9988/psdns/internal/config"
	"github.com/vitus9988/psdns/internal/privhelper"
	"github.com/vitus9988/psdns/internal/supervisor"
)

// Start brings up the servers for mode ("proxy"|"resolve"|"run"). On a caller
// error (already running, invalid mode, bad config) the promise rejects with a
// friendly message. A partial bind failure resolves normally and arrives in the
// State's Listeners[].Err, so the UI can report "some listeners failed" while
// the rest keep working — but when *nothing* came up the servers are stopped
// again and the error is returned, so the UI does not show a running session
// that is bound to nothing (which is how a duplicate instance fighting over :53
// looked like a successful start).
func (a *App) Start(mode string) (supervisor.State, error) {
	st, _, err := a.startWithContext(context.Background(), mode)
	return st, err
}

func (a *App) startWithContext(parentCtx context.Context, mode string) (supervisor.State, bool, error) {
	if a.secondInstance.Load() {
		return a.sup.Status(), false, errors.New("이미 다른 psdns 가 실행 중이에요. 그 창에서 켜 주세요")
	}
	m := supervisor.Mode(mode)
	if !m.Valid() {
		return a.sup.Status(), false, friendlyStartErr(supervisor.ErrInvalidMode)
	}
	if a.sup.Status().Running {
		return a.sup.Status(), false, friendlyStartErr(supervisor.ErrAlreadyRunning)
	}

	// On macOS, binding a privileged DNS port (<1024, e.g. :53) requires root.
	// Prompt once BEFORE starting servers so the single helper session serves
	// both :53 DNS and elevated networksetup calls with zero prompts on Stop.
	if needsPrivHelper(m, a.sup.Config()) {
		ctx, cancel := context.WithTimeout(parentCtx, privAuthTimeout)
		sess, err := privhelperStart(ctx)
		cancel()
		if err != nil {
			return a.sup.Status(), false, friendlyPrivErr(err)
		}
		a.sysproxyMu.Lock()
		if a.quitting.Load() || parentCtx.Err() != nil {
			a.sysproxyMu.Unlock()
			_ = sess.Close()
			return a.sup.Status(), false, errors.New("앱을 종료하는 중이에요")
		}
		a.closePrivSessionLocked()
		a.privSess = sess
		a.sup.SetDNSBackend(sess)
		a.sysproxyMu.Unlock()
	}

	if err := a.sup.Start(m); err != nil {
		a.clearPrivSession()
		return a.sup.Status(), false, friendlyStartErr(err)
	}
	st := a.sup.WaitSettled(settleDelay)
	if msg, allFailed := allListenersFailed(st); allFailed {
		a.sysproxyMu.Lock()
		_ = a.sup.Stop()
		a.sup.SetDNSBackend(nil)
		a.closePrivSessionLocked()
		a.sysproxyMu.Unlock()
		return a.sup.Status(), false, errors.New(msg)
	}
	sysProxyProblem := a.maybeApplySystemProxy(st)
	return st, sysProxyProblem, nil
}

// Stop tears down all servers. The system proxy is restored before the servers
// go down so the OS is never left pointing at a closing listener. The restore
// and the server teardown happen under sysproxyMu so they cannot interleave with
// a maybeApplySystemProxy from a racing Start (Wails may dispatch Start and Stop
// on separate goroutines): either the apply runs first and this restore undoes
// it, or this teardown runs first and the apply sees Running==false and skips.
func (a *App) Stop() (supervisor.State, error) {
	a.sysproxyMu.Lock()
	a.restoreSystemProxyLocked()
	err := a.sup.Stop()
	if a.sup != nil {
		a.sup.SetDNSBackend(nil)
	}
	a.closePrivSessionLocked()
	a.sysproxyMu.Unlock()
	if err != nil {
		return a.sup.Status(), friendlyStopErr(err)
	}
	return a.sup.Status(), nil
}

// teardownServers restores OS proxy settings, stops running servers (releasing
// :53 while the helper is still alive), and closes any active helper session.
func (a *App) teardownServers() {
	a.sysproxyMu.Lock()
	a.restoreSystemProxyLocked()
	if a.sup != nil {
		if err := a.sup.Stop(); err != nil && !errors.Is(err, supervisor.ErrNotRunning) {
			log.Printf("gui: server shutdown: %v", err)
		}
		a.sup.SetDNSBackend(nil)
	}
	a.closePrivSessionLocked()
	a.sysproxyMu.Unlock()
}

// needsPrivHelper reports whether starting mode with cfg should elevate via
// the macOS session helper (darwin non-root + DNS mode on a port < 1024).
func needsPrivHelper(mode supervisor.Mode, cfg config.Config) bool {
	if !privhelperSupported() {
		return false
	}
	if mode != supervisor.ModeRun && mode != supervisor.ModeResolve {
		return false
	}
	return supervisor.IsPrivilegedPort(cfg.DNSListen)
}

func (a *App) clearPrivSession() {
	a.sysproxyMu.Lock()
	if a.sup != nil {
		a.sup.SetDNSBackend(nil)
	}
	a.closePrivSessionLocked()
	a.sysproxyMu.Unlock()
}

func (a *App) closePrivSessionLocked() {
	if a.privSess == nil {
		return
	}
	if err := a.privSess.Close(); err != nil {
		log.Printf("gui: privhelper close: %v", err)
	}
	a.privSess = nil
}

// allListenersFailed reports whether every listener of a just-started session is
// down, and returns the reasons (already friendly, from classifyBindErr) to show.
// A session with no listeners at all is not treated as failed — that is not a
// state Start produces, and guessing would turn an unknown into a false error.
func allListenersFailed(st supervisor.State) (string, bool) {
	if len(st.Listeners) == 0 {
		return "", false
	}
	var msgs []string
	for _, l := range st.Listeners {
		if l.Up {
			return "", false
		}
		if l.Err != "" {
			msgs = append(msgs, l.Err)
		}
	}
	if len(msgs) == 0 {
		msgs = append(msgs, "서버를 시작하지 못했어요.")
	}
	return strings.Join(msgs, "\n"), true
}

func hasFailedListener(st supervisor.State) bool {
	for _, l := range st.Listeners {
		if !l.Up || l.Err != "" {
			return true
		}
	}
	return false
}

func friendlyPrivErr(err error) error {
	if errors.Is(err, privhelper.ErrAuthCanceled) {
		return errors.New("관리자 권한 승인이 취소되었어요. 권한 없이 쓰려면 '프록시' 모드를 선택해 주세요")
	}
	return fmt.Errorf("관리자 권한으로 로컬 DNS를 시작하지 못했어요: %v", err)
}

func friendlyStartErr(err error) error {
	switch {
	case errors.Is(err, supervisor.ErrAlreadyRunning):
		return errors.New("이미 켜져 있어요")
	case errors.Is(err, supervisor.ErrInvalidMode):
		return errors.New("알 수 없는 모드예요")
	default:
		return err
	}
}

// friendlyStopErr keeps the supervisor's internal wording out of the UI: a stray
// Stop (double click, or a Start that already rolled itself back) would otherwise
// surface the raw "supervisor: not running".
func friendlyStopErr(err error) error {
	if errors.Is(err, supervisor.ErrNotRunning) {
		return errors.New("이미 꺼져 있어요")
	}
	return err
}
