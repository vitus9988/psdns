package gui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/vitus9988/psdns/internal/config"
	"github.com/vitus9988/psdns/internal/privhelper"
	"github.com/vitus9988/psdns/internal/supervisor"
	"github.com/vitus9988/psdns/internal/sysproxy"
	"github.com/vitus9988/psdns/internal/uiconfig"
)

type fakePrivSession struct {
	order    *[]string
	startErr error
	gotFrag  config.FragStrategy
}

func (f *fakePrivSession) StartDNS(_ context.Context, cfg config.Config) (string, error) {
	*f.order = append(*f.order, "start_dns")
	f.gotFrag = cfg.Frag
	if f.startErr != nil {
		return "", f.startErr
	}
	return cfg.DNSListen, nil
}

func (f *fakePrivSession) StopDNS(context.Context) error {
	*f.order = append(*f.order, "stop_dns")
	return nil
}

func (f *fakePrivSession) Apply(sysproxy.Settings, sysproxy.Backup) error {
	*f.order = append(*f.order, "apply")
	return nil
}

func (f *fakePrivSession) Restore(sysproxy.Backup) error {
	*f.order = append(*f.order, "restore")
	return nil
}

func (f *fakePrivSession) Disable() error {
	*f.order = append(*f.order, "disable")
	return nil
}

func (f *fakePrivSession) Close() error {
	*f.order = append(*f.order, "close")
	return nil
}

func TestStartStopRunTLSRecordWithPrivHelper(t *testing.T) {
	redirectConfigDir(t)
	events := recordEvents(t)

	var order []string
	sess := &fakePrivSession{order: &order}

	prevSup, prevStart := privhelperSupported, privhelperStart
	prevSysSup, prevCur := sysproxySupported, sysproxyCurrent
	prevApplyOps, prevRestoreOps := sysproxyApplyWithOps, sysproxyRestoreWithOps
	t.Cleanup(func() {
		privhelperSupported, privhelperStart = prevSup, prevStart
		sysproxySupported, sysproxyCurrent = prevSysSup, prevCur
		sysproxyApplyWithOps, sysproxyRestoreWithOps = prevApplyOps, prevRestoreOps
	})

	privhelperSupported = func() bool { return true }
	privhelperStart = func(context.Context) (privhelper.Session, error) {
		order = append(order, "auth")
		return sess, nil
	}
	sysproxySupported = func() bool { return true }
	sysproxyCurrent = func() (sysproxy.DetectedProxy, error) { return sysproxy.DetectedProxy{}, nil }
	sysproxyApplyWithOps = func(s sysproxy.Settings, ops sysproxy.Ops) (bool, error) {
		if ops != sess {
			t.Errorf("ApplyWithOps ops = %v, want active privhelper session", ops)
		}
		return true, ops.Apply(s, sysproxy.Backup{})
	}
	sysproxyRestoreWithOps = func(ops sysproxy.Ops) (bool, error) {
		if ops != sess {
			t.Errorf("RestoreWithOps ops = %v, want active privhelper session", ops)
		}
		return true, ops.Restore(sysproxy.Backup{})
	}

	a := &App{sup: supervisor.New(config.Default())}
	a.setRuntimeContext(context.Background())
	cfg := uiconfig.FromConfig(config.Default())
	cfg.DNSListen = "127.0.0.1:53"
	cfg.ProxyListen, cfg.SocksListen = "127.0.0.1:0", "127.0.0.1:0"
	cfg.Frag = string(config.FragTLSRecord)
	cfg.SetSystemProxy = true
	if _, err := a.SetConfig(cfg); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}

	st, err := a.Start("run")
	if err != nil {
		t.Fatalf("Start(run): %v", err)
	}
	if !st.Running || st.Mode != supervisor.ModeRun {
		t.Fatalf("state = %+v, want running ModeRun", st)
	}
	if sess.gotFrag != config.FragTLSRecord {
		t.Fatalf("frag = %q, want %q", sess.gotFrag, config.FragTLSRecord)
	}
	for _, l := range st.Listeners {
		if !l.Up || l.Err != "" {
			t.Fatalf("listener %s not up cleanly: %+v", l.Kind, l)
		}
	}

	if _, err := a.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// Exact ordering contract: auth -> start_dns -> apply -> restore -> stop_dns -> close.
	// Restoring proxy and stopping :53 MUST happen while the root helper is alive.
	wantOrder := []string{"auth", "start_dns", "apply", "restore", "stop_dns", "close"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("lifecycle order = %v, want %v", order, wantOrder)
	}
	if !slices.Contains(*events, "sysproxy:applied") || !slices.Contains(*events, "sysproxy:restored") {
		t.Fatalf("events = %v, want applied + restored", *events)
	}
}

func TestStartPrivHelperAuthCanceledIsFriendly(t *testing.T) {
	redirectConfigDir(t)
	prevSup, prevStart := privhelperSupported, privhelperStart
	t.Cleanup(func() { privhelperSupported, privhelperStart = prevSup, prevStart })

	privhelperSupported = func() bool { return true }
	privhelperStart = func(context.Context) (privhelper.Session, error) {
		return nil, privhelper.ErrAuthCanceled
	}

	a := &App{sup: supervisor.New(config.Default())}
	st, err := a.Start("run")
	if err == nil || !strings.Contains(err.Error(), "취소") {
		t.Fatalf("Start canceled err = %v, want friendly cancel message", err)
	}
	if st.Running {
		t.Fatal("canceled start must not leave supervisor running")
	}
}

func TestPrivHelperNotPromptedWhenUnnecessary(t *testing.T) {
	redirectConfigDir(t)
	prevSup, prevStart := privhelperSupported, privhelperStart
	t.Cleanup(func() { privhelperSupported, privhelperStart = prevSup, prevStart })

	privhelperSupported = func() bool { return true }
	privhelperStart = func(context.Context) (privhelper.Session, error) {
		t.Fatal("privhelperStart must not be called for ModeProxy or non-privileged DNS port")
		return nil, errors.New("unexpected")
	}

	a := &App{sup: supervisor.New(config.Default())}
	cfg := uiconfig.FromConfig(config.Default())
	cfg.ProxyListen, cfg.SocksListen = "127.0.0.1:0", "127.0.0.1:0"
	cfg.DNSListen = "127.0.0.1:5353"
	cfg.SetSystemProxy = false
	if _, err := a.SetConfig(cfg); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}

	if _, err := a.Start("proxy"); err != nil {
		t.Fatalf("Start(proxy): %v", err)
	}
	_, _ = a.Stop()

	if _, err := a.Start("run"); err != nil {
		t.Fatalf("Start(run on 5353): %v", err)
	}
	_, _ = a.Stop()
}

func TestTerminationClosesPrivHelperAndRestoresProxy(t *testing.T) {
	redirectConfigDir(t)
	var order []string
	sess := &fakePrivSession{order: &order}

	prevSup, prevStart := privhelperSupported, privhelperStart
	prevSysSup, prevCur := sysproxySupported, sysproxyCurrent
	prevApplyOps, prevRestoreOps := sysproxyApplyWithOps, sysproxyRestoreWithOps
	t.Cleanup(func() {
		privhelperSupported, privhelperStart = prevSup, prevStart
		sysproxySupported, sysproxyCurrent = prevSysSup, prevCur
		sysproxyApplyWithOps, sysproxyRestoreWithOps = prevApplyOps, prevRestoreOps
	})

	privhelperSupported = func() bool { return true }
	privhelperStart = func(context.Context) (privhelper.Session, error) { return sess, nil }
	sysproxySupported = func() bool { return true }
	sysproxyCurrent = func() (sysproxy.DetectedProxy, error) { return sysproxy.DetectedProxy{}, nil }
	sysproxyApplyWithOps = func(s sysproxy.Settings, ops sysproxy.Ops) (bool, error) {
		return true, ops.Apply(s, sysproxy.Backup{})
	}
	sysproxyRestoreWithOps = func(ops sysproxy.Ops) (bool, error) {
		return true, ops.Restore(sysproxy.Backup{})
	}

	a := &App{sup: supervisor.New(config.Default())}
	cfg := uiconfig.FromConfig(config.Default())
	cfg.DNSListen = "127.0.0.1:53"
	cfg.ProxyListen, cfg.SocksListen = "127.0.0.1:0", "127.0.0.1:0"
	cfg.SetSystemProxy = true
	if _, err := a.SetConfig(cfg); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}
	if _, err := a.Start("run"); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Simulate macOS ⌘Q / Dock Quit / SIGTERM teardown.
	a.shutdownForTermination()

	wantOrder := []string{"start_dns", "apply", "restore", "stop_dns", "close"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("termination order = %v, want %v", order, wantOrder)
	}
}
