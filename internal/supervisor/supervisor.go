// Package supervisor owns the runtime config and the running server set for the
// psdns GUI. It is the single control surface the UI drives: Start/Stop/Status/
// SetConfig. It reuses the same internal packages the CLI uses (doh, resolver,
// dnssrv, proxy) and knows nothing about Wails or HTTP, so it stays trivially
// unit-testable and could back the CLI too.
package supervisor

import (
	"context"
	"log"
	"net"
	"sync"
	"time"

	"github.com/vitus9988/psdns/internal/config"
	"github.com/vitus9988/psdns/internal/dnssrv"
	"github.com/vitus9988/psdns/internal/doh"
	"github.com/vitus9988/psdns/internal/proxy"
	"github.com/vitus9988/psdns/internal/resolver"
)

// DNSBackend runs the local DNS server for ModeResolve and ModeRun. When nil
// on a Supervisor, the in-process *dnssrv.Server is used. On macOS the GUI
// injects a privhelper.Session so :53 binds under the root helper while HTTP
// and SOCKS5 proxies remain unprivileged.
type DNSBackend interface {
	StartDNS(ctx context.Context, cfg config.Config) (boundAddr string, err error)
	StopDNS(ctx context.Context) error
}

// Listener is the live status of one underlying server.
type Listener struct {
	Kind     string `json:"kind"` // KindDNS | KindHTTP | KindSOCKS
	Addr     string `json:"addr"` // actual bound address (may differ from config on fallback)
	Up       bool   `json:"up"`
	Err      string `json:"err,omitempty"`      // friendly bind/serve error when Up is false
	Fallback bool   `json:"fallback,omitempty"` // bound to an alternate port (configured one was unusable)
}

// State is a point-in-time snapshot returned by Status.
type State struct {
	Running   bool          `json:"running"`
	Mode      Mode          `json:"mode,omitempty"`
	Config    config.Config `json:"config"`
	Listeners []Listener    `json:"listeners"`
	StartedAt time.Time     `json:"startedAt,omitempty"`
}

// Supervisor owns the current config and the running server set. Every method is
// safe for concurrent use.
type Supervisor struct {
	// opMu serializes whole Start/Stop operations, so a Start can never begin
	// while a Stop is still waiting for the previous run's serve goroutines to
	// release their sockets — otherwise the new run would race the old one for
	// the same port (visible as a spurious "port already in use" on a quick
	// stop/start, worst on the DNS port, which has no fallback). It is always
	// taken before mu; serve goroutines take only mu, so there is no inversion.
	opMu sync.Mutex

	mu       sync.Mutex
	cfg      config.Config
	mode     Mode
	running  bool
	stopping bool // set by Stop so serve goroutines treat their return as clean
	started  time.Time
	// serveWG tracks this run's serve goroutines from the moment they are
	// created (not from when they start serving), which is what lets Stop wait
	// out one that has not even bound its socket yet.
	serveWG *sync.WaitGroup

	// Underlying servers are one-shot (their listeners cannot be reopened after
	// Close/Shutdown), so a fresh set is allocated on every Start.
	dns        *dnssrv.Server
	dnsBackend DNSBackend // optional remote DNS runner (macOS privhelper)
	dnsActive  bool       // true when dnsBackend started a listener this run
	http       *proxy.HTTPProxy
	sock       *proxy.SOCKSProxy

	listeners map[string]*Listener // keyed by Kind; updated by serve goroutines
}

// New returns a Supervisor seeded with cfg (use config.Default()).
func New(cfg config.Config) *Supervisor {
	return &Supervisor{cfg: cfg, listeners: map[string]*Listener{}}
}

// SetDNSBackend installs (or clears, with nil) a remote DNS runner used by the
// next Start for ModeResolve/ModeRun. Safe to call while stopped; ignored if
// a session is already running.
func (s *Supervisor) SetDNSBackend(b DNSBackend) {
	s.mu.Lock()
	if !s.running {
		s.dnsBackend = b
	}
	s.mu.Unlock()
}

// Start brings up the servers for mode. It returns an error only for caller
// mistakes (already running, bad mode, bad DoH config). Per-listener bind
// failures (e.g. :53 permission denied, port in use) are NOT returned here —
// the underlying servers report them through ListenAndServe, so they surface
// asynchronously via Status().Listeners[i].Err. Use WaitSettled to give them a
// moment to appear.
func (s *Supervisor) Start(mode Mode) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return ErrAlreadyRunning
	}
	if !mode.Valid() {
		return ErrInvalidMode
	}

	client, err := doh.NewExchanger(s.cfg.DoHURL, s.cfg.DoHBootstrap, s.cfg.DoHFallbacks, s.cfg.Timeout, s.cfg.DoHHedgeDelay)
	if err != nil {
		return err // bad endpoint URL — a config error worth showing inline
	}

	s.listeners = map[string]*Listener{}
	s.stopping = false
	// A fresh WaitGroup per run: Stop waits on the one belonging to the run it
	// tears down, so it can never be advanced by a later run's goroutines.
	wg := &sync.WaitGroup{}
	s.serveWG = wg
	res := resolver.New(client)
	res.Fallback = resolver.SystemLookup

	switch mode {
	case ModeProxy:
		s.startProxies(wg, res)
	case ModeResolve:
		s.startDNS(wg, client)
	case ModeRun:
		s.startDNS(wg, client)
		s.startProxies(wg, res)
	}

	s.mode = mode
	s.running = true
	s.started = time.Now()
	return nil
}

// runListener runs serve in a goroutine tracked by wg and records any non-close
// error on l. Must be called while s.mu is held.
func (s *Supervisor) runListener(wg *sync.WaitGroup, l *Listener, serve func() error) {
	kind, addr := l.Kind, l.Addr
	wg.Add(1)
	go func() {
		defer wg.Done()
		serr := serve() // blocks until Close/Shutdown or a bind failure
		// Classify before taking mu: on Windows it queries the OS for the
		// port's owner, which must not hold up Status/Stop.
		var msg string
		if serr != nil && !isClosed(serr) {
			msg = classifyBindErr(kind, addr, serr)
		}
		s.mu.Lock()
		l.Up = false
		if msg != "" && !s.stopping {
			l.Err = msg
		}
		s.mu.Unlock()
	}()
}

// startProxyListener binds a TCP proxy with automatic port fallback, records
// the actual bound address, then serves it. Binding is synchronous so the
// result (an Up listener with its real address, or a friendly error) is settled
// before Start returns; only the accept loop runs in a goroutine.
// Must be called while s.mu is held.
func (s *Supervisor) startProxyListener(wg *sync.WaitGroup, kind, addr string, p interface{ Serve(net.Listener) error }) {
	l := &Listener{Kind: kind, Addr: addr}
	s.listeners[kind] = l
	ln, err := listenTCPFallback(addr)
	if err != nil {
		l.Err = classifyBindErr(kind, addr, err)
		return
	}
	l.Addr = ln.Addr().String()
	l.Up = true
	l.Fallback = fellBack(addr, l.Addr)
	s.runListener(wg, l, func() error { return p.Serve(ln) })
}

// startProxies creates and starts both HTTP and SOCKS5 proxies.
// Must be called while s.mu is held.
func (s *Supervisor) startProxies(wg *sync.WaitGroup, res *resolver.Resolver) {
	s.http = proxy.NewHTTP(res, s.cfg)
	s.sock = proxy.NewSOCKS(res, s.cfg)
	s.startProxyListener(wg, KindHTTP, s.cfg.ProxyListen, s.http)
	s.startProxyListener(wg, KindSOCKS, s.cfg.SocksListen, s.sock)
}

// startDNS starts either the injected remote DNSBackend (e.g. macOS privhelper)
// or an in-process dnssrv.Server. Must be called while s.mu is held.
func (s *Supervisor) startDNS(wg *sync.WaitGroup, client doh.Exchanger) {
	if s.dnsBackend != nil {
		l := &Listener{Kind: KindDNS, Addr: s.cfg.DNSListen}
		s.listeners[KindDNS] = l
		timeout := s.cfg.Timeout
		if timeout <= 0 {
			timeout = 10 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		addr, derr := s.dnsBackend.StartDNS(ctx, s.cfg)
		cancel()
		if derr != nil {
			l.Err = classifyBindErr(KindDNS, s.cfg.DNSListen, derr)
			return
		}
		if addr != "" {
			l.Addr = addr
		}
		l.Up = true
		s.dnsActive = true
		return
	}
	s.dns = dnssrv.New(client, s.cfg.DNSListen, s.cfg.Timeout)
	l := &Listener{Kind: KindDNS, Addr: s.cfg.DNSListen, Up: true}
	s.listeners[KindDNS] = l
	s.runListener(wg, l, s.dns.ListenAndServe)
}

// Stop tears down all running servers and does not return until their serve
// goroutines have exited, so every port is actually free by then. The instances
// are discarded; the next Start allocates fresh ones.
//
// The wait matters because teardown only *asks* the servers to stop: a goroutine
// that had not yet reached its bind can still open the socket afterwards (it then
// sees the closed flag and releases it), and a Start racing that window would
// collide with the run it is replacing — a spurious "port already in use",
// unrecoverable on the DNS port, which has no fallback. opMu holds off any Start
// until this wait completes.
func (s *Supervisor) Stop() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return ErrNotRunning
	}
	s.stopping = true
	if s.http != nil {
		_ = s.http.Close()
	}
	if s.sock != nil {
		_ = s.sock.Close()
	}
	if s.dns != nil {
		if err := s.dns.Shutdown(); err != nil {
			log.Printf("supervisor: dns shutdown: %v", err)
		}
	}
	var remoteDNS DNSBackend
	if s.dnsActive {
		remoteDNS = s.dnsBackend
		s.dnsActive = false
	}
	s.http, s.sock, s.dns = nil, nil, nil
	// Drop the stale listener snapshot so Status stops reporting the (now
	// Up:false) listeners of the run that just ended; the next Start allocates a
	// fresh set. A serve goroutine still unwinding may set Up=false on its own
	// *Listener after this, but that pointer is now orphaned so the write is
	// harmless (and still guarded by s.mu).
	s.listeners = map[string]*Listener{}
	s.running = false
	s.mode = ""
	wg := s.serveWG
	s.serveWG = nil
	// Release mu before waiting: the goroutines take it on their way out, and
	// remoteDNS.StopDNS runs an IPC round-trip while opMu still holds off Start.
	s.mu.Unlock()
	if remoteDNS != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := remoteDNS.StopDNS(ctx); err != nil {
			log.Printf("supervisor: remote dns shutdown: %v", err)
		}
		cancel()
	}
	if wg != nil {
		wg.Wait()
	}
	return nil
}

// Status returns a snapshot of the current state. Listeners are reported in a
// stable order (dns, http, socks) for predictable UI rendering and tests.
func (s *Supervisor) Status() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := State{Running: s.running, Mode: s.mode, Config: s.cfg}
	if s.running {
		st.StartedAt = s.started
	}
	for _, kind := range []string{KindDNS, KindHTTP, KindSOCKS} {
		if l, ok := s.listeners[kind]; ok {
			st.Listeners = append(st.Listeners, *l)
		}
	}
	return st
}

// Config returns the current configuration.
func (s *Supervisor) Config() config.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

// SetConfig replaces the config. It is rejected while running, so the live
// servers always match the reported config; changes apply on the next Start.
func (s *Supervisor) SetConfig(c config.Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return ErrAlreadyRunning
	}
	s.cfg = c
	return nil
}

// WaitSettled sleeps a short interval then returns the current Status. Start is
// non-blocking and bind failures land a moment later, so callers that want the
// failure reflected in the response (e.g. the GUI's Start handler) use this.
func (s *Supervisor) WaitSettled(d time.Duration) State {
	time.Sleep(d)
	return s.Status()
}
