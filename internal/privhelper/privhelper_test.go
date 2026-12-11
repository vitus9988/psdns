package privhelper

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/vitus9988/psdns/internal/config"
	"github.com/vitus9988/psdns/internal/sysproxy"
)

func newMockDoHURL(t *testing.T, answerIP string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64*1024))
		q := new(dns.Msg)
		if err := q.Unpack(body); err != nil || len(q.Question) == 0 {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		resp := new(dns.Msg)
		resp.SetReply(q)
		resp.Answer = append(resp.Answer, &dns.A{
			Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
			A:   net.ParseIP(answerIP),
		})
		packed, _ := resp.Pack()
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(packed)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/dns-query"
}

type fakeSysproxyHooks struct {
	mu           sync.Mutex
	applied      []sysproxy.Settings
	restored     []sysproxy.Backup
	disabled     int
	applyErr     error
	restoreErr   error
	disableErr   error
	restoredDone chan struct{}
}

func installFakeHelperSysproxy(t *testing.T) *fakeSysproxyHooks {
	t.Helper()
	h := &fakeSysproxyHooks{restoredDone: make(chan struct{}, 4)}
	prevApply, prevRestore, prevDisable := helperApplySysProxy, helperRestoreSysProxy, helperDisableSysProxy
	helperApplySysProxy = func(s sysproxy.Settings) error {
		h.mu.Lock()
		h.applied = append(h.applied, s)
		err := h.applyErr
		h.mu.Unlock()
		return err
	}
	helperRestoreSysProxy = func(b sysproxy.Backup) error {
		h.mu.Lock()
		h.restored = append(h.restored, b)
		err := h.restoreErr
		h.mu.Unlock()
		select {
		case h.restoredDone <- struct{}{}:
		default:
		}
		return err
	}
	helperDisableSysProxy = func() error {
		h.mu.Lock()
		h.disabled++
		err := h.disableErr
		h.mu.Unlock()
		return err
	}
	t.Cleanup(func() {
		helperApplySysProxy = prevApply
		helperRestoreSysProxy = prevRestore
		helperDisableSysProxy = prevDisable
	})
	return h
}

// startInProcessSession launches the real startWithLauncher + serveFromBootstrap
// loop in a goroutine over a real Unix domain socket, bypassing only osascript
// and root-UID enforcement so the full IPC stack runs hermetically in go test.
func startInProcessSession(t *testing.T) (Session, <-chan error, *string) {
	t.Helper()
	var seenBootPath string
	helperDone := make(chan error, 1)
	launch := func(_ context.Context, _ string, bootPath string) error {
		seenBootPath = bootPath
		go func() {
			helperDone <- serveFromBootstrap([]string{bootPath})
		}()
		return nil
	}
	sess, err := startWithLauncher(context.Background(), "psdns-gui", launch, func(net.Conn) error { return nil })
	if err != nil {
		t.Fatalf("startWithLauncher: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess, helperDone, &seenBootPath
}

func TestSessionFullLifecycle(t *testing.T) {
	hooks := installFakeHelperSysproxy(t)
	sess, helperDone, bootPath := startInProcessSession(t)

	// Bootstrap file containing the one-time token must be removed immediately.
	if _, err := os.Stat(*bootPath); !os.IsNotExist(err) {
		t.Fatalf("bootstrap file %s still exists after helper startup", *bootPath)
	}

	// Start a real DNS server on an ephemeral loopback port through the helper.
	cfg := config.Default()
	cfg.DoHURL = newMockDoHURL(t, "198.51.100.77")
	cfg.DNSListen = "127.0.0.1:0"
	cfg.Timeout = 5 * time.Second

	boundAddr, err := sess.StartDNS(context.Background(), cfg)
	if err != nil {
		t.Fatalf("StartDNS: %v", err)
	}
	if boundAddr == "" || boundAddr == "127.0.0.1:0" {
		t.Fatalf("StartDNS boundAddr = %q, want resolved port", boundAddr)
	}

	// Query the DNS server end-to-end over both UDP and TCP.
	for _, proto := range []string{"udp", "tcp"} {
		q := new(dns.Msg)
		q.SetQuestion("example.com.", dns.TypeA)
		cl := &dns.Client{Net: proto, Timeout: 2 * time.Second}
		resp, _, err := cl.Exchange(q, boundAddr)
		if err != nil {
			t.Fatalf("%s DNS query via helper failed: %v", proto, err)
		}
		if len(resp.Answer) == 0 {
			t.Fatalf("%s DNS query returned no answers", proto)
		}
	}

	// Apply, restore, and disable system proxy through the helper.
	s := sysproxy.Settings{Host: "127.0.0.1", Port: 8080, Bypass: sysproxy.DefaultBypass()}
	backup := sysproxy.Backup{Version: 1, OS: "darwin", AppliedProxy: "127.0.0.1:8080"}
	if err := sess.Apply(s, backup); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if err := sess.Restore(backup); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if err := sess.Disable(); err != nil {
		t.Fatalf("Disable: %v", err)
	}

	if err := sess.StopDNS(context.Background()); err != nil {
		t.Fatalf("StopDNS: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Close must be idempotent.
	if err := sess.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// Calls after Close fail with net.ErrClosed.
	if err := sess.StopDNS(context.Background()); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("StopDNS after Close = %v, want net.ErrClosed", err)
	}

	select {
	case err := <-helperDone:
		if err != nil {
			t.Fatalf("helper exited with error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("helper did not exit after Close")
	}

	hooks.mu.Lock()
	defer hooks.mu.Unlock()
	if len(hooks.applied) != 1 || len(hooks.restored) != 1 || hooks.disabled != 1 {
		t.Fatalf("hooks: applied=%d restored=%d disabled=%d, want 1/1/1",
			len(hooks.applied), len(hooks.restored), hooks.disabled)
	}
}

func TestHelperCrashRecoveryRestoresProxyAndStopsDNS(t *testing.T) {
	hooks := installFakeHelperSysproxy(t)

	// Wire a raw helper connection directly so we can simulate GUI SIGKILL
	// (sudden socket EOF / parentDead signal without sending shutdown).
	clientConn, helperConn := net.Pipe()
	parentDead := make(chan struct{})
	helperDone := make(chan error, 1)
	const token = "deadbeef0123456789"
	go func() {
		helperDone <- runHelperConn(helperConn, token, parentDead)
	}()

	sc := newScanner(clientConn)
	if err := authenticatePeer(clientConn, sc, token); err != nil {
		t.Fatalf("authenticatePeer: %v", err)
	}
	sess := &clientSession{conn: clientConn, sc: sc}

	cfg := config.Default()
	cfg.DoHURL = newMockDoHURL(t, "198.51.100.88")
	cfg.DNSListen = "127.0.0.1:0"
	cfg.Timeout = 5 * time.Second
	boundAddr, err := sess.StartDNS(context.Background(), cfg)
	if err != nil {
		t.Fatalf("StartDNS: %v", err)
	}

	s := sysproxy.Settings{Host: "127.0.0.1", Port: 8080, Bypass: []string{"localhost"}}
	backup := sysproxy.Backup{Version: 1, OS: "darwin", AppliedProxy: "127.0.0.1:8080"}
	if err := sess.Apply(s, backup); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// Simulate sudden GUI death via parent-exit notification (no shutdown RPC).
	close(parentDead)

	select {
	case <-hooks.restoredDone:
	case <-time.After(3 * time.Second):
		t.Fatal("helper did not auto-restore sysproxy after parent exit")
	}
	select {
	case err := <-helperDone:
		if err != nil {
			t.Fatalf("helper exited with error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("helper did not exit after parent death")
	}
	_ = clientConn.Close()

	// The DNS port must have been released by cleanup.
	ln, err := net.Listen("tcp", boundAddr)
	if err != nil {
		t.Fatalf("DNS port %s still occupied after helper cleanup: %v", boundAddr, err)
	}
	_ = ln.Close()
}

func TestStartDNSBusPortPreservesEADDRINUSE(t *testing.T) {
	installFakeHelperSysproxy(t)
	sess, _, _ := startInProcessSession(t)

	// Occupy a loopback UDP+TCP port first so StartDNS hits EADDRINUSE.
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	defer func() { _ = pc.Close() }()

	cfg := config.Default()
	cfg.DoHURL = newMockDoHURL(t, "198.51.100.1")
	cfg.DNSListen = pc.LocalAddr().String()
	_, err = sess.StartDNS(context.Background(), cfg)
	if err == nil {
		t.Fatal("StartDNS on busy port must fail")
	}
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("StartDNS error = %v, want wrapped syscall.EADDRINUSE", err)
	}
}

func TestHelperSecurityRejectsInvalidRequests(t *testing.T) {
	installFakeHelperSysproxy(t)
	sess, _, _ := startInProcessSession(t)

	// Non-loopback DNS listen address must be rejected.
	cfg := config.Default()
	cfg.DNSListen = "0.0.0.0:5353"
	if _, err := sess.StartDNS(context.Background(), cfg); err == nil {
		t.Error("non-loopback DNSListen must be rejected")
	}

	// Non-loopback proxy host must be rejected.
	if err := sess.Apply(sysproxy.Settings{Host: "10.0.0.5", Port: 8080}, sysproxy.Backup{}); err == nil {
		t.Error("non-loopback proxy host must be rejected")
	}

	// Invalid bypass entries (flag injection / shell metacharacters) must be rejected.
	for _, bad := range []string{"-setwebproxy", "foo;rm -rf /", "a b", ""} {
		err := sess.Apply(sysproxy.Settings{Host: "127.0.0.1", Port: 8080, Bypass: []string{bad}}, sysproxy.Backup{})
		if err == nil {
			t.Errorf("bad bypass entry %q must be rejected", bad)
		}
	}

	// Unknown RPC op must be rejected.
	cs := sess.(*clientSession)
	if err := cs.call(context.Background(), "exec_shell", nil, nil); err == nil {
		t.Error("unknown RPC op must be rejected")
	}
}

func TestAuthenticationAndPeerCheckRejections(t *testing.T) {
	t.Run("peer check rejects non-root", func(t *testing.T) {
		launch := func(_ context.Context, _ string, bootPath string) error {
			raw, _ := os.ReadFile(bootPath)
			var boot bootstrapConfig
			_ = json.Unmarshal(raw, &boot)
			go func() {
				c, err := net.Dial("unix", boot.SockPath)
				if err == nil {
					time.Sleep(100 * time.Millisecond)
					_ = c.Close()
				}
			}()
			return nil
		}
		_, err := startWithLauncher(context.Background(), "psdns-gui", launch, func(net.Conn) error {
			return errors.New("peer uid = 501, want 0")
		})
		if err == nil || !strings.Contains(err.Error(), "uid = 501") {
			t.Fatalf("got err = %v, want peer uid rejection", err)
		}
	})

	t.Run("bad token rejected", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer func() { _ = c1.Close(); _ = c2.Close() }()
		go func() {
			_ = runHelperConn(c2, "wrong-token", nil)
		}()
		err := authenticatePeer(c1, newScanner(c1), "expected-token")
		if err == nil || !strings.Contains(err.Error(), "token mismatch") {
			t.Fatalf("got err = %v, want token mismatch", err)
		}
	})

	t.Run("non-auth first message rejected", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer func() { _ = c1.Close(); _ = c2.Close() }()
		go func() {
			_ = writeJSONLine(c2, rpcRequest{Op: opStopDNS})
			var resp rpcResponse
			_ = readJSONLine(newScanner(c2), &resp)
		}()
		err := authenticatePeer(c1, newScanner(c1), "expected-token")
		if err == nil || !strings.Contains(err.Error(), "non-auth") {
			t.Fatalf("got err = %v, want non-auth rejection", err)
		}
	})

	t.Run("launcher error propagates", func(t *testing.T) {
		launch := func(context.Context, string, string) error { return ErrAuthCanceled }
		_, err := startWithLauncher(context.Background(), "psdns-gui", launch, func(net.Conn) error { return nil })
		if !errors.Is(err, ErrAuthCanceled) {
			t.Fatalf("got err = %v, want ErrAuthCanceled", err)
		}
	})

	t.Run("context cancel aborts accept wait", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		launch := func(context.Context, string, string) error {
			cancel()
			return nil
		}
		_, err := startWithLauncher(ctx, "psdns-gui", launch, func(net.Conn) error { return nil })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got err = %v, want context.Canceled", err)
		}
	})
}

func TestRunDispatchAndValidationHelpers(t *testing.T) {
	// Normal args are not intercepted.
	if handled, err := Run(nil); handled || err != nil {
		t.Fatalf("Run(nil) = (%v, %v), want (false, nil)", handled, err)
	}
	if handled, err := Run([]string{"--other"}); handled || err != nil {
		t.Fatalf("Run(--other) = (%v, %v), want (false, nil)", handled, err)
	}
	// ServeFlag with missing path is handled and returns an error.
	if handled, err := Run([]string{ServeFlag}); !handled || err == nil {
		t.Fatalf("Run(ServeFlag) = (%v, %v), want (true, error)", handled, err)
	}
	// ServeFlag with corrupt JSON deletes the bootstrap file and errors.
	badBoot := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(badBoot, []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if handled, err := Run([]string{ServeFlag, badBoot}); !handled || err == nil {
		t.Fatalf("Run(ServeFlag bad json) = (%v, %v), want (true, error)", handled, err)
	}
	if _, err := os.Stat(badBoot); !os.IsNotExist(err) {
		t.Error("corrupt bootstrap file must still be deleted")
	}

	// Error kind round-trip.
	if got := classifyErrKind(syscall.EACCES); got != errKindEACCES {
		t.Fatalf("classifyErrKind(EACCES) = %q", got)
	}
	if !errors.Is(reconstructErr(errKindEACCES, "denied"), syscall.EACCES) {
		t.Fatal("reconstructErr(eacces) must wrap syscall.EACCES")
	}
	if !errors.Is(reconstructErr(errKindEADDRINUSE, "busy"), syscall.EADDRINUSE) {
		t.Fatal("reconstructErr(eaddrinuse) must wrap syscall.EADDRINUSE")
	}
	if err := reconstructErr("", ""); err == nil {
		t.Fatal("reconstructErr empty must still return an error")
	}

	// Loopback validation edge cases.
	for _, good := range []string{"127.0.0.1:53", "[::1]:53", "localhost:5353", "127.0.0.1:0"} {
		if err := validateLoopbackListen(good); err != nil {
			t.Errorf("validateLoopbackListen(%q) = %v, want nil", good, err)
		}
	}
	for _, bad := range []string{"bad", "0.0.0.0:53", "192.168.1.1:53", "127.0.0.1:99999", "127.0.0.1:-1"} {
		if err := validateLoopbackListen(bad); err == nil {
			t.Errorf("validateLoopbackListen(%q) = nil, want error", bad)
		}
	}
}
