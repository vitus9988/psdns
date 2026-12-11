//go:build darwin

package privhelper

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAppleScriptCommandEscaping(t *testing.T) {
	exe := `/Users/김민성/My "Apps"/it's here\psdns.app/Contents/MacOS/psdns-gui`
	boot := `/tmp/psdns-123/boot.json`
	got := appleScriptCommand(exe, boot)

	if !strings.Contains(got, "with administrator privileges") {
		t.Fatalf("missing administrator privileges clause: %s", got)
	}
	if !strings.Contains(got, `\"Apps\"`) {
		t.Fatalf("double quotes must be AppleScript-escaped: %s", got)
	}
	if !strings.Contains(got, `it'\\''s`) {
		t.Fatalf("single quotes must be shell-escaped then AppleScript-escaped: %s", got)
	}
	if !strings.Contains(got, LaunchFlag) || !strings.Contains(got, boot) {
		t.Fatalf("missing launch flag or boot path: %s", got)
	}
}

func TestClassifyOsascriptErr(t *testing.T) {
	if err := classifyOsascriptErr(nil, nil); err != nil {
		t.Fatalf("nil err = %v, want nil", err)
	}
	for _, out := range []string{
		"execution error: User canceled. (-128)",
		"script error (-128)",
	} {
		err := classifyOsascriptErr(errors.New("exit status 1"), []byte(out))
		if !errors.Is(err, ErrAuthCanceled) {
			t.Errorf("classifyOsascriptErr(%q) = %v, want ErrAuthCanceled", out, err)
		}
	}
	other := classifyOsascriptErr(errors.New("exit status 1"), []byte("something else"))
	if errors.Is(other, ErrAuthCanceled) || !strings.Contains(other.Error(), "something else") {
		t.Errorf("unexpected generic classification: %v", other)
	}
}

func TestSupportedDarwin(t *testing.T) {
	prevLook, prevEuid := lookOsascript, getEuid
	t.Cleanup(func() { lookOsascript, getEuid = prevLook, prevEuid })

	getEuid = func() int { return 501 }
	lookOsascript = func() error { return nil }
	if !Supported() {
		t.Error("non-root with osascript must be supported")
	}

	getEuid = func() int { return 0 }
	if Supported() {
		t.Error("already running as root does not need privhelper")
	}

	getEuid = func() int { return 501 }
	lookOsascript = func() error { return errors.New("not found") }
	if Supported() {
		t.Error("missing osascript must not be supported")
	}
}

func TestLaunchPrivilegedViaStub(t *testing.T) {
	prev := runOsascript
	t.Cleanup(func() { runOsascript = prev })

	// Non-existent executable is rejected before invoking osascript.
	if err := launchPrivileged(context.Background(), filepath.Join(t.TempDir(), "missing"), "/tmp/b.json"); err == nil {
		t.Fatal("missing executable must fail")
	}

	exe := filepath.Join(t.TempDir(), "psdns-gui")
	if err := os.WriteFile(exe, []byte("stub"), 0o700); err != nil {
		t.Fatal(err)
	}

	var capturedScript string
	runOsascript = func(_ context.Context, script string) ([]byte, error) {
		capturedScript = script
		return nil, nil
	}
	if err := launchPrivileged(context.Background(), exe, "/tmp/boot.json"); err != nil {
		t.Fatalf("launchPrivileged happy path: %v", err)
	}
	if !strings.Contains(capturedScript, exe) {
		t.Fatalf("script missing exe path: %s", capturedScript)
	}

	runOsascript = func(context.Context, string) ([]byte, error) {
		return []byte("User canceled. (-128)"), errors.New("exit status 1")
	}
	if err := launchPrivileged(context.Background(), exe, "/tmp/boot.json"); !errors.Is(err, ErrAuthCanceled) {
		t.Fatalf("canceled launch = %v, want ErrAuthCanceled", err)
	}
}

func TestVerifyPeerRootRejectsUnprivilegedUser(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("test expects non-root user")
	}
	dir, err := createPrivateSocketDir()
	if err != nil {
		t.Fatalf("createPrivateSocketDir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sock := filepath.Join(dir, "c.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		c, err := net.Dial("unix", sock)
		if err == nil {
			time.Sleep(100 * time.Millisecond)
			_ = c.Close()
		}
	}()

	srvConn, err := ln.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	defer func() { _ = srvConn.Close() }()

	err = verifyPeerRoot(srvConn)
	if err == nil || !strings.Contains(err.Error(), "want 0 (root)") {
		t.Fatalf("verifyPeerRoot on non-root peer = %v, want uid != 0 error", err)
	}
}

func TestWatchParentExitFiresWhenProcessDies(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "5")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	done := make(chan struct{})
	defer close(done)

	exited := watchParentExit(cmd.Process.Pid, done)
	// Kill the watched process and wait for it to be reaped.
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("watchParentExit did not fire after watched process died")
	}
}

func TestWatchParentExitStopsOnDone(t *testing.T) {
	done := make(chan struct{})
	exited := watchParentExit(os.Getpid(), done)
	close(done)
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("watchParentExit did not exit after done closed")
	}
}
