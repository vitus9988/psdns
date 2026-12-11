// Package privhelper implements a session-scoped macOS privileged helper that
// lets the unprivileged psdns GUI bind 127.0.0.1:53 (UDP/TCP) and apply/restore
// system web proxies via networksetup with a single administrator prompt on
// Start and zero prompts on Stop, Quit, or crash recovery.
//
// The package is pure Go (CGO_ENABLED=0). Only launcher_darwin.go is macOS-
// specific; the IPC protocol, allowlisted validation, session client, and
// helper server loop compile and run unit tests on every OS.
package privhelper

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"syscall"

	"github.com/vitus9988/psdns/internal/sysproxy"
)

const (
	// LaunchFlag is invoked by osascript as root to detach ServeFlag into its
	// own session with stdio closed, so osascript returns immediately.
	LaunchFlag = "--priv-helper-launch"
	// ServeFlag is the detached root helper process serving allowlisted RPCs.
	ServeFlag = "--priv-helper-serve"

	// maxLineBytes bounds a single NDJSON RPC frame over the Unix socket.
	maxLineBytes = 1 << 20

	opAuth            = "auth"
	opStartDNS        = "start_dns"
	opStopDNS         = "stop_dns"
	opNetsetupApply   = "netsetup_apply"
	opNetsetupRestore = "netsetup_restore"
	opNetsetupDisable = "netsetup_disable"
	opShutdown        = "shutdown"

	errKindEACCES     = "eacces"
	errKindEADDRINUSE = "eaddrinuse"
)

// ErrAuthCanceled is returned when the user dismisses the macOS administrator
// authentication dialog.
var ErrAuthCanceled = errors.New("privhelper: administrator authentication canceled")

type bootstrapConfig struct {
	SockPath  string `json:"sockPath"`
	Token     string `json:"token"`
	ParentPID int    `json:"parentPid"`
}

type rpcRequest struct {
	Op      string          `json:"op"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

type rpcResponse struct {
	OK      bool            `json:"ok"`
	Err     string          `json:"err,omitempty"`
	ErrKind string          `json:"errKind,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type authReq struct {
	Token string `json:"token"`
}

type startDNSReq struct {
	DoHURL          string   `json:"dohUrl"`
	DoHBootstrap    string   `json:"dohBootstrap"`
	DoHFallbacks    []string `json:"dohFallbacks,omitempty"`
	DoHHedgeDelayNs int64    `json:"dohHedgeDelayNs"`
	DNSListen       string   `json:"dnsListen"`
	TimeoutNs       int64    `json:"timeoutNs"`
}

type startDNSResp struct {
	Addr string `json:"addr"`
}

type netsetupApplyReq struct {
	Settings sysproxy.Settings `json:"settings"`
	Backup   sysproxy.Backup   `json:"backup"`
}

type netsetupRestoreReq struct {
	Backup sysproxy.Backup `json:"backup"`
}

// validateLoopbackListen ensures the root helper only ever binds loopback
// addresses (never exposing a root-bound listener on 0.0.0.0 or LAN).
func validateLoopbackListen(addr string) error {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("privhelper: bad listen address %q: %w", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return fmt.Errorf("privhelper: invalid listen port in %q", addr)
	}
	if !isLoopbackHost(host) {
		return fmt.Errorf("privhelper: listen host must be loopback: %q", host)
	}
	return nil
}

// validateProxySettings enforces the helper trust boundary for networksetup
// proxy settings: loopback host only, valid port, and safe bypass entries.
func validateProxySettings(s sysproxy.Settings) error {
	if !isLoopbackHost(s.Host) {
		return fmt.Errorf("privhelper: proxy host must be loopback: %q", s.Host)
	}
	if s.Port <= 0 || s.Port > 65535 {
		return fmt.Errorf("privhelper: invalid proxy port %d", s.Port)
	}
	for _, entry := range s.Bypass {
		if err := validateBypassEntry(entry); err != nil {
			return err
		}
	}
	return nil
}

func validateBypassEntry(s string) error {
	if s == "" || len(s) > 256 {
		return fmt.Errorf("privhelper: invalid bypass entry length")
	}
	if strings.HasPrefix(s, "-") {
		return fmt.Errorf("privhelper: bypass entry must not start with '-': %q", s)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '.' || c == '-' ||
			c == '*' || c == ':' || c == '/'
		if !ok {
			return fmt.Errorf("privhelper: invalid character in bypass entry %q", s)
		}
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// classifyErrKind tags well-known syscall bind errors so the client side can
// reconstruct wrapped errors that supervisor.classifyBindErr recognises.
func classifyErrKind(err error) string {
	switch {
	case isAddrInUse(err):
		return errKindEADDRINUSE
	case isAccessDenied(err):
		return errKindEACCES
	default:
		return ""
	}
}

func reconstructErr(kind, msg string) error {
	if msg == "" {
		msg = "helper request failed"
	}
	switch kind {
	case errKindEADDRINUSE:
		return fmt.Errorf("%w: %s", syscall.EADDRINUSE, msg)
	case errKindEACCES:
		return fmt.Errorf("%w: %s", syscall.EACCES, msg)
	default:
		return errors.New(msg)
	}
}

func newScanner(r io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 4096), maxLineBytes)
	return sc
}

func writeJSONLine(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	_, err = w.Write(b)
	return err
}

func readJSONLine(sc *bufio.Scanner, v any) error {
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return err
		}
		return io.EOF
	}
	return json.Unmarshal(sc.Bytes(), v)
}
