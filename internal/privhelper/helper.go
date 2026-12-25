package privhelper

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"sync"
	"time"

	"github.com/vitus9988/psdns/internal/dnssrv"
	"github.com/vitus9988/psdns/internal/doh"
	"github.com/vitus9988/psdns/internal/sysproxy"
)

// Test seams for helper-side OS mutations. Production uses sysproxy.*OS
// (which never touch the backup file on disk — the unprivileged GUI owns that).
var (
	helperApplySysProxy   = sysproxy.ApplyOS
	helperRestoreSysProxy = sysproxy.RestoreOS
	helperDisableSysProxy = sysproxy.DisableOS
)

// Run intercepts privileged-helper invocations passed to psdns-gui before Wails
// initializes. It returns handled=true when args start with LaunchFlag or
// ServeFlag; normal launches return (false, nil).
func Run(args []string) (handled bool, err error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case LaunchFlag:
		return true, detachAndServe(args[1:])
	case ServeFlag:
		return true, serveFromBootstrap(args[1:])
	default:
		return false, nil
	}
}

func serveFromBootstrap(args []string) error {
	if len(args) != 1 || args[0] == "" {
		return errors.New("privhelper: missing bootstrap file path")
	}
	bootPath := args[0]
	raw, err := os.ReadFile(bootPath)
	// Always delete the bootstrap file immediately so the one-time token never
	// lingers on disk, even if parsing or dialing fails.
	_ = os.Remove(bootPath)
	if err != nil {
		return fmt.Errorf("privhelper: read bootstrap: %w", err)
	}

	var boot bootstrapConfig
	if err := json.Unmarshal(raw, &boot); err != nil {
		return fmt.Errorf("privhelper: parse bootstrap: %w", err)
	}
	if boot.SockPath == "" || boot.Token == "" || boot.ParentPID <= 0 {
		return errors.New("privhelper: incomplete bootstrap config")
	}

	conn, err := net.DialTimeout("unix", boot.SockPath, authReadTimeout)
	if err != nil {
		return fmt.Errorf("privhelper: connect to GUI socket: %w", err)
	}
	defer func() { _ = conn.Close() }()

	done := make(chan struct{})
	defer close(done)
	parentDead := watchParentExit(boot.ParentPID, done)
	return runHelperConn(conn, boot.Token, parentDead)
}

type helperState struct {
	mu            sync.Mutex
	dnsSrv        *dnssrv.Server
	proxyApplied  bool
	appliedBackup *sysproxy.Backup
	cleanedUp     bool
}

func (h *helperState) cleanup() {
	h.mu.Lock()
	if h.cleanedUp {
		h.mu.Unlock()
		return
	}
	h.cleanedUp = true
	dns := h.dnsSrv
	h.dnsSrv = nil
	restore := h.proxyApplied && h.appliedBackup != nil
	var backup sysproxy.Backup
	if restore {
		backup = *h.appliedBackup
	}
	h.proxyApplied = false
	h.appliedBackup = nil
	h.mu.Unlock()

	// Restore OS proxy first so traffic stops routing to the GUI before teardown.
	if restore {
		if err := helperRestoreSysProxy(backup); err != nil {
			log.Printf("privhelper: cleanup sysproxy restore: %v", err)
		}
	}
	if dns != nil {
		if err := dns.Shutdown(); err != nil {
			log.Printf("privhelper: cleanup dns shutdown: %v", err)
		}
	}
}

func runHelperConn(conn net.Conn, token string, parentDead <-chan struct{}) error {
	sc := newScanner(conn)
	authPayload, err := json.Marshal(authReq{Token: token})
	if err != nil {
		return err
	}
	_ = conn.SetDeadline(time.Now().Add(authReadTimeout))
	if err := writeJSONLine(conn, rpcRequest{Op: opAuth, Payload: authPayload}); err != nil {
		return fmt.Errorf("privhelper: send auth: %w", err)
	}
	var authResp rpcResponse
	if err := readJSONLine(sc, &authResp); err != nil {
		return fmt.Errorf("privhelper: read auth ack: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})
	if !authResp.OK {
		return fmt.Errorf("privhelper: auth rejected: %s", authResp.Err)
	}

	state := &helperState{}
	defer state.cleanup()

	loopDone := make(chan struct{})
	defer close(loopDone)
	if parentDead != nil {
		go func() {
			select {
			case <-parentDead:
				// Unblock readJSONLine immediately so defer state.cleanup() runs.
				_ = conn.Close()
			case <-loopDone:
			}
		}()
	}

	for {
		var req rpcRequest
		if err := readJSONLine(sc, &req); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
				return nil
			}
			return err
		}
		resp, quit := state.dispatch(req)
		if err := writeJSONLine(conn, resp); err != nil {
			return nil
		}
		if quit {
			return nil
		}
	}
}

func (h *helperState) dispatch(req rpcRequest) (resp rpcResponse, quit bool) {
	switch req.Op {
	case opStartDNS:
		return h.handleStartDNS(req.Payload), false
	case opStopDNS:
		return h.handleStopDNS(), false
	case opNetsetupApply:
		return h.handleNetsetupApply(req.Payload), false
	case opNetsetupRestore:
		return h.handleNetsetupRestore(req.Payload), false
	case opNetsetupDisable:
		return h.handleNetsetupDisable(), false
	case opShutdown:
		h.cleanup()
		return rpcResponse{OK: true}, true
	default:
		return rpcResponse{OK: false, Err: fmt.Sprintf("unknown op %q", req.Op)}, false
	}
}

func (h *helperState) handleStartDNS(raw json.RawMessage) rpcResponse {
	var req startDNSReq
	if err := json.Unmarshal(raw, &req); err != nil {
		return rpcResponse{OK: false, Err: fmt.Sprintf("bad start_dns payload: %v", err)}
	}
	if err := validateLoopbackListen(req.DNSListen); err != nil {
		return rpcResponse{OK: false, Err: err.Error()}
	}
	timeout := time.Duration(req.TimeoutNs)
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	hedgeDelay := time.Duration(req.DoHHedgeDelayNs)
	if hedgeDelay < 0 {
		hedgeDelay = 0
	}
	client, err := doh.NewExchanger(req.DoHURL, req.DoHBootstrap, req.DoHFallbacks, timeout, hedgeDelay)
	if err != nil {
		return rpcResponse{OK: false, Err: err.Error()}
	}

	h.mu.Lock()
	prev := h.dnsSrv
	h.dnsSrv = nil
	h.mu.Unlock()
	if prev != nil {
		_ = prev.Shutdown()
	}

	srv := dnssrv.New(client, req.DNSListen, timeout)
	addr, err := srv.Start()
	if err != nil {
		return rpcResponse{OK: false, Err: err.Error(), ErrKind: classifyErrKind(err)}
	}

	h.mu.Lock()
	h.dnsSrv = srv
	h.mu.Unlock()

	data, _ := json.Marshal(startDNSResp{Addr: addr})
	return rpcResponse{OK: true, Data: data}
}

func (h *helperState) handleStopDNS() rpcResponse {
	h.mu.Lock()
	srv := h.dnsSrv
	h.dnsSrv = nil
	h.mu.Unlock()
	if srv != nil {
		if err := srv.Shutdown(); err != nil {
			return rpcResponse{OK: false, Err: err.Error()}
		}
	}
	return rpcResponse{OK: true}
}

func (h *helperState) handleNetsetupApply(raw json.RawMessage) rpcResponse {
	var req netsetupApplyReq
	if err := json.Unmarshal(raw, &req); err != nil {
		return rpcResponse{OK: false, Err: fmt.Sprintf("bad netsetup_apply payload: %v", err)}
	}
	if err := validateProxySettings(req.Settings); err != nil {
		return rpcResponse{OK: false, Err: err.Error()}
	}
	if err := sysproxy.ValidateBackup(req.Backup); err != nil {
		return rpcResponse{OK: false, Err: err.Error()}
	}

	// Record the backup before mutating the OS so even a partial failure is
	// undone automatically if the GUI crashes or disconnects.
	backupCopy := req.Backup
	h.mu.Lock()
	h.appliedBackup = &backupCopy
	h.proxyApplied = true
	h.mu.Unlock()

	if err := helperApplySysProxy(req.Settings); err != nil {
		return rpcResponse{OK: false, Err: err.Error()}
	}
	return rpcResponse{OK: true}
}

func (h *helperState) handleNetsetupRestore(raw json.RawMessage) rpcResponse {
	var req netsetupRestoreReq
	if err := json.Unmarshal(raw, &req); err != nil {
		return rpcResponse{OK: false, Err: fmt.Sprintf("bad netsetup_restore payload: %v", err)}
	}
	if err := sysproxy.ValidateBackup(req.Backup); err != nil {
		return rpcResponse{OK: false, Err: err.Error()}
	}
	if err := helperRestoreSysProxy(req.Backup); err != nil {
		return rpcResponse{OK: false, Err: err.Error()}
	}
	h.clearProxyState()
	return rpcResponse{OK: true}
}

func (h *helperState) handleNetsetupDisable() rpcResponse {
	if err := helperDisableSysProxy(); err != nil {
		return rpcResponse{OK: false, Err: err.Error()}
	}
	h.clearProxyState()
	return rpcResponse{OK: true}
}

func (h *helperState) clearProxyState() {
	h.mu.Lock()
	h.proxyApplied = false
	h.appliedBackup = nil
	h.mu.Unlock()
}
