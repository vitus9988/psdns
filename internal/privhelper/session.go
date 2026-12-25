package privhelper

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/vitus9988/psdns/internal/config"
	"github.com/vitus9988/psdns/internal/sysproxy"
)

const (
	// handshakeTimeout bounds how long Start waits for the detached helper to
	// connect back and authenticate after the launcher succeeds.
	handshakeTimeout = 10 * time.Second
	// authReadTimeout bounds the auth frame read once the Unix socket connects.
	authReadTimeout = 5 * time.Second
	// defaultRPCTimeout bounds helper calls that don't receive a caller ctx
	// (such as sysproxy.Ops methods).
	defaultRPCTimeout = 15 * time.Second
	// shutdownTimeout bounds the graceful shutdown RPC during Stop/Quit/⌘Q.
	shutdownTimeout = 3 * time.Second
)

// Session is an authenticated, session-scoped handle to the macOS root helper.
// It directly satisfies both supervisor.DNSBackend and sysproxy.Ops, so the
// same single authentication covers :53 DNS binding and networksetup proxy
// automation for the lifetime of a Start/Stop session.
type Session interface {
	StartDNS(ctx context.Context, cfg config.Config) (boundAddr string, err error)
	StopDNS(ctx context.Context) error
	Apply(s sysproxy.Settings, backup sysproxy.Backup) error
	Restore(b sysproxy.Backup) error
	Disable() error
	Close() error
}

// Start prompts once for administrator approval on macOS, launches the detached
// root helper, authenticates its reverse Unix-socket connection, and returns a
// ready Session.
func Start(ctx context.Context) (Session, error) {
	if !Supported() {
		return nil, errors.New("privhelper: not supported in this environment")
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("privhelper: resolve executable: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return startWithLauncher(ctx, exe, launchPrivileged, verifyPeerRoot)
}

type launchFunc func(ctx context.Context, exePath, bootPath string) error
type peerCheckFunc func(conn net.Conn) error

type acceptResult struct {
	conn net.Conn
	err  error
}

func startWithLauncher(ctx context.Context, exePath string, launch launchFunc, verifyPeer peerCheckFunc) (Session, error) {
	dir, err := createPrivateSocketDir()
	if err != nil {
		return nil, fmt.Errorf("privhelper: create socket dir: %w", err)
	}
	keepDir := false
	defer func() {
		if !keepDir {
			_ = os.RemoveAll(dir)
		}
	}()

	token, err := randomToken()
	if err != nil {
		return nil, fmt.Errorf("privhelper: generate token: %w", err)
	}

	sockPath := filepath.Join(dir, "c.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("privhelper: listen unix socket: %w", err)
	}
	if err := chmodSocket(sockPath); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("privhelper: chmod socket: %w", err)
	}

	bootPath := filepath.Join(dir, "boot.json")
	bootData, err := json.Marshal(bootstrapConfig{
		SockPath:  sockPath,
		Token:     token,
		ParentPID: os.Getpid(),
	})
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	if err := os.WriteFile(bootPath, bootData, 0o600); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("privhelper: write bootstrap: %w", err)
	}

	accepted := make(chan acceptResult, 1)
	go func() {
		c, aerr := ln.Accept()
		accepted <- acceptResult{conn: c, err: aerr}
	}()

	if err := launch(ctx, exePath, bootPath); err != nil {
		_ = ln.Close()
		<-accepted
		return nil, err
	}

	conn, err := acceptHelperConn(ctx, ln, accepted)
	if err != nil {
		return nil, err
	}

	if err := verifyPeer(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}

	sc := newScanner(conn)
	if err := authenticatePeer(conn, sc, token); err != nil {
		_ = conn.Close()
		return nil, err
	}

	keepDir = true
	return &clientSession{
		conn: conn,
		sc:   sc,
		dir:  dir,
	}, nil
}

// acceptHelperConn waits for the detached helper to connect back and closes ln
// immediately on arrival, timeout, or cancellation so only one connection can
// ever attach to this session.
func acceptHelperConn(ctx context.Context, ln net.Listener, accepted <-chan acceptResult) (net.Conn, error) {
	timer := time.NewTimer(handshakeTimeout)
	defer timer.Stop()

	var abortErr error
	select {
	case res := <-accepted:
		_ = ln.Close()
		if res.err != nil {
			return nil, fmt.Errorf("privhelper: accept helper: %w", res.err)
		}
		return res.conn, nil
	case <-timer.C:
		abortErr = errors.New("privhelper: timed out waiting for helper connection")
	case <-ctx.Done():
		abortErr = ctx.Err()
	}

	_ = ln.Close()
	if res := <-accepted; res.conn != nil {
		_ = res.conn.Close()
	}
	return nil, abortErr
}

func authenticatePeer(conn net.Conn, sc *bufio.Scanner, wantToken string) error {
	_ = conn.SetDeadline(time.Now().Add(authReadTimeout))
	defer func() { _ = conn.SetDeadline(time.Time{}) }()

	var req rpcRequest
	if err := readJSONLine(sc, &req); err != nil {
		return fmt.Errorf("privhelper: read auth: %w", err)
	}
	if req.Op != opAuth {
		_ = writeJSONLine(conn, rpcResponse{OK: false, Err: "authentication required"})
		return errors.New("privhelper: peer sent non-auth first message")
	}
	var p authReq
	if err := json.Unmarshal(req.Payload, &p); err != nil {
		_ = writeJSONLine(conn, rpcResponse{OK: false, Err: "bad auth payload"})
		return fmt.Errorf("privhelper: bad auth payload: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(p.Token), []byte(wantToken)) != 1 {
		_ = writeJSONLine(conn, rpcResponse{OK: false, Err: "invalid token"})
		return errors.New("privhelper: token mismatch")
	}
	return writeJSONLine(conn, rpcResponse{OK: true})
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

type clientSession struct {
	mu     sync.Mutex
	conn   net.Conn
	sc     *bufio.Scanner
	dir    string
	closed bool
}

func (s *clientSession) call(ctx context.Context, op string, payload any, out any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return net.ErrClosed
	}

	deadline := time.Now().Add(defaultRPCTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = s.conn.SetDeadline(deadline)
	defer func() { _ = s.conn.SetDeadline(time.Time{}) }()

	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		raw = b
	}
	if err := writeJSONLine(s.conn, rpcRequest{Op: op, Payload: raw}); err != nil {
		return err
	}
	var resp rpcResponse
	if err := readJSONLine(s.sc, &resp); err != nil {
		return err
	}
	if !resp.OK {
		return reconstructErr(resp.ErrKind, resp.Err)
	}
	if out != nil && len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, out); err != nil {
			return err
		}
	}
	return nil
}

func (s *clientSession) StartDNS(ctx context.Context, cfg config.Config) (string, error) {
	req := startDNSReq{
		DoHURL:          cfg.DoHURL,
		DoHBootstrap:    cfg.DoHBootstrap,
		DoHFallbacks:    cfg.DoHFallbacks,
		DoHHedgeDelayNs: int64(cfg.DoHHedgeDelay),
		DNSListen:       cfg.DNSListen,
		TimeoutNs:       int64(cfg.Timeout),
	}
	var resp startDNSResp
	if err := s.call(ctx, opStartDNS, req, &resp); err != nil {
		return "", err
	}
	return resp.Addr, nil
}

func (s *clientSession) StopDNS(ctx context.Context) error {
	return s.call(ctx, opStopDNS, nil, nil)
}

func (s *clientSession) Apply(settings sysproxy.Settings, backup sysproxy.Backup) error {
	return s.call(context.Background(), opNetsetupApply, netsetupApplyReq{
		Settings: settings,
		Backup:   backup,
	}, nil)
}

func (s *clientSession) Restore(backup sysproxy.Backup) error {
	return s.call(context.Background(), opNetsetupRestore, netsetupRestoreReq{
		Backup: backup,
	}, nil)
}

func (s *clientSession) Disable() error {
	return s.call(context.Background(), opNetsetupDisable, nil, nil)
}

func (s *clientSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	conn := s.conn
	sc := s.sc
	dir := s.dir
	s.mu.Unlock()

	_ = conn.SetDeadline(time.Now().Add(shutdownTimeout))
	_ = writeJSONLine(conn, rpcRequest{Op: opShutdown})
	var resp rpcResponse
	_ = readJSONLine(sc, &resp)
	err := conn.Close()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
	return err
}
