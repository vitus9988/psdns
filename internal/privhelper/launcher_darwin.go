//go:build darwin

package privhelper

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const adminPrompt = "psdns가 로컬 DNS(53번 포트)와 시스템 프록시를 설정하려면 관리자 권한이 필요합니다."

// Test seams for darwin OS calls.
var (
	lookOsascript = func() error { _, err := exec.LookPath("osascript"); return err }
	getEuid       = os.Geteuid
	runOsascript  = func(ctx context.Context, script string) ([]byte, error) {
		return exec.CommandContext(ctx, "osascript", "-e", script).CombinedOutput()
	}
)

// Supported reports whether the macOS privileged helper path should be used:
// macOS with osascript available and running as a non-root user.
func Supported() bool {
	return getEuid() != 0 && lookOsascript() == nil
}

// createPrivateSocketDir allocates a short 0700 directory under /tmp so the
// Unix socket path stays well below macOS's 104-byte sun_path limit while
// blocking access from other non-root local users.
func createPrivateSocketDir() (string, error) {
	dir, err := os.MkdirTemp("/tmp", "psdns-*")
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func chmodSocket(path string) error {
	return os.Chmod(path, 0o600)
}

// appleScriptCommand builds the AppleScript snippet that invokes exePath with
// LaunchFlag and bootPath under administrator privileges. Both shell single-
// quoting and AppleScript string escaping are applied so spaces, quotes, or
// Unicode characters in the .app path cannot inject shell commands.
func appleScriptCommand(exePath, bootPath string) string {
	shCmd := shellSingleQuote(exePath) + " " + shellSingleQuote(LaunchFlag) + " " + shellSingleQuote(bootPath)
	return fmt.Sprintf(
		`do shell script "%s" with administrator privileges with prompt "%s"`,
		escapeAppleScriptString(shCmd),
		escapeAppleScriptString(adminPrompt),
	)
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func escapeAppleScriptString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}

func launchPrivileged(ctx context.Context, exePath, bootPath string) error {
	info, err := os.Stat(exePath)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("privhelper: invalid executable path %q", exePath)
	}
	script := appleScriptCommand(exePath, bootPath)
	out, err := runOsascript(ctx, script)
	if err != nil {
		return classifyOsascriptErr(err, out)
	}
	return nil
}

func classifyOsascriptErr(err error, out []byte) error {
	if err == nil {
		return nil
	}
	lower := strings.ToLower(string(out))
	if strings.Contains(lower, "user canceled") || strings.Contains(lower, "(-128)") {
		return ErrAuthCanceled
	}
	msg := strings.TrimSpace(string(out))
	if msg == "" {
		return fmt.Errorf("privhelper: osascript failed: %w", err)
	}
	return fmt.Errorf("privhelper: osascript failed: %s (%w)", msg, err)
}

// detachAndServe is invoked by osascript as root: it spawns the long-lived
// ServeFlag child detached from stdio and session so osascript exits cleanly
// without hanging on open pipes.
func detachAndServe(args []string) error {
	if len(args) != 1 || args[0] == "" {
		return errors.New("privhelper: launch missing bootstrap path")
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("privhelper: executable: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("privhelper: open %s: %w", os.DevNull, err)
	}
	defer func() { _ = devNull.Close() }()

	cmd := exec.Command(exe, ServeFlag, args[0])
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = devNull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("privhelper: start detached helper: %w", err)
	}
	return nil
}

// verifyPeerRoot checks kernel-verified Unix socket peer credentials to ensure
// only a root (UID 0) process can attach to the GUI's control socket.
func verifyPeerRoot(conn net.Conn) error {
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return errors.New("privhelper: peer conn has no syscall.Conn")
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return fmt.Errorf("privhelper: syscall conn: %w", err)
	}
	var (
		cred    *unix.Xucred
		credErr error
	)
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	}); err != nil {
		return fmt.Errorf("privhelper: control fd: %w", err)
	}
	if credErr != nil {
		return fmt.Errorf("privhelper: peer cred: %w", credErr)
	}
	if cred.Uid != 0 {
		return fmt.Errorf("privhelper: peer uid = %d, want 0 (root)", cred.Uid)
	}
	return nil
}

// watchParentExit returns a channel that closes as soon as the parent GUI PID
// exits (including SIGKILL), using macOS kqueue EVFILT_PROC/NOTE_EXIT with zero
// busy-polling. Stopping early via done closes the kqueue cleanly.
func watchParentExit(pid int, done <-chan struct{}) <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		defer close(ch)
		kq, err := unix.Kqueue()
		if err != nil {
			waitParentPoll(pid, done)
			return
		}
		defer func() { _ = unix.Close(kq) }()

		ev := unix.Kevent_t{
			Ident:  uint64(pid),
			Filter: unix.EVFILT_PROC,
			Flags:  unix.EV_ADD | unix.EV_ONESHOT,
			Fflags: unix.NOTE_EXIT,
		}
		if _, err := unix.Kevent(kq, []unix.Kevent_t{ev}, nil, nil); err != nil {
			// ESRCH means the parent already exited before registration.
			if errors.Is(err, unix.ESRCH) {
				return
			}
			waitParentPoll(pid, done)
			return
		}

		// Double-check parent liveness after registering to close any race.
		if err := unix.Kill(pid, 0); errors.Is(err, unix.ESRCH) {
			return
		}

		events := make([]unix.Kevent_t, 1)
		ts := unix.NsecToTimespec(200_000_000) // 200ms wakeup so done exits promptly
		for {
			select {
			case <-done:
				return
			default:
			}
			n, err := unix.Kevent(kq, nil, events, &ts)
			if err != nil {
				if errors.Is(err, unix.EINTR) {
					continue
				}
				return
			}
			if n > 0 {
				return
			}
		}
	}()
	return ch
}

func waitParentPoll(pid int, done <-chan struct{}) {
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for {
		if err := unix.Kill(pid, 0); errors.Is(err, unix.ESRCH) {
			return
		}
		select {
		case <-done:
			return
		case <-t.C:
		}
	}
}
