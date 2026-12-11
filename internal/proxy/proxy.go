// Package proxy implements local HTTP CONNECT and SOCKS5 proxies that resolve
// targets over DoH and fragment the TLS ClientHello, bypassing both DNS and
// SNI-based HTTPS blocking for any app pointed at them.
package proxy

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"github.com/vitus9988/psdns/internal/config"
	"github.com/vitus9988/psdns/internal/frag"
	"github.com/vitus9988/psdns/internal/resolver"
)

// maxTLSRecord is the maximum TLS plaintext fragment length (RFC 8446 §5.1).
const maxTLSRecord = 16384

// minDialTimeout floors the per-IP dial budget so that, with many resolved
// addresses, no single attempt is starved into an instant failure.
const minDialTimeout = 2 * time.Second

// happyEyeballsDelay staggers parallel TCP dial attempts across candidate IPs
// (RFC 8305 style): a healthy primary IP connects well before 250ms with zero
// extra SYN packets, while a blackholed/tarpitted primary falls over in 250ms
// instead of burning 2-5 seconds sequentially.
const happyEyeballsDelay = 250 * time.Millisecond

// maxParallelDials caps how many candidate IPs are dialed concurrently.
const maxParallelDials = 4

// drainTimeout bounds how long Close waits for active connection handlers to
// return after their client conns have been closed. Closing a client conn wakes
// the relay io.Copy almost immediately, so this is only a safety net against a
// wedged handler; a closing proxy never blocks longer than this.
const drainTimeout = 250 * time.Millisecond

// dialUpstream resolves host over DoH and dials the first reachable IP using
// staggered parallel attempts. If every DoH-returned IP fails to connect (e.g.
// split-horizon corporate/VPN DNS or a GeoDNS mismatch) and res.Fallback is
// wired, it invalidates the cached entry and retries once with any new IPs from
// the OS resolver. The returned connection has TCP_NODELAY enabled so fragment
// writes stay separate segments.
func dialUpstream(ctx context.Context, res *resolver.Resolver, host, port string, timeout time.Duration) (net.Conn, error) {
	ips, err := res.Resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	conn, err := dialIPs(ctx, ips, port, timeout)
	if err == nil {
		return conn, nil
	}
	if res.Fallback != nil && net.ParseIP(host) == nil && ctx.Err() == nil {
		res.Invalidate(host)
		if fips, ferr := res.Fallback(ctx, host); ferr == nil && len(fips) > 0 {
			extra := unseenIPs(fips, ips)
			if len(extra) > 0 {
				if fconn, fderr := dialIPs(ctx, extra, port, timeout); fderr == nil {
					return fconn, nil
				}
			}
		}
	}
	return nil, err
}

func unseenIPs(candidates, tried []net.IP) []net.IP {
	seen := make(map[string]struct{}, len(tried))
	for _, ip := range tried {
		seen[ip.String()] = struct{}{}
	}
	var out []net.IP
	for _, ip := range candidates {
		s := ip.String()
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, ip)
		}
	}
	return out
}

func dialIPs(ctx context.Context, ips []net.IP, port string, timeout time.Duration) (net.Conn, error) {
	if len(ips) == 0 {
		return nil, errors.New("no addresses to dial")
	}
	if len(ips) == 1 {
		d := &net.Dialer{Timeout: timeout}
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ips[0].String(), port))
		if err != nil {
			return nil, err
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
		}
		return conn, nil
	}

	per := timeout / time.Duration(len(ips))
	if per < minDialTimeout {
		per = minDialTimeout
	}
	if per > timeout {
		per = timeout
	}

	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type dialResult struct {
		conn net.Conn
		err  error
	}
	results := make(chan dialResult, len(ips))
	startAttempt := func(ip net.IP) {
		go func() {
			d := &net.Dialer{Timeout: per}
			c, err := d.DialContext(dialCtx, "tcp", net.JoinHostPort(ip.String(), port))
			if err == nil {
				if tc, ok := c.(*net.TCPConn); ok {
					_ = tc.SetNoDelay(true)
				}
			}
			results <- dialResult{conn: c, err: err}
		}()
	}

	next := 0
	inFlight := 0
	completed := 0
	var lastErr error

	var timer *time.Timer
	stopTimer := func() {
		if timer == nil {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer = nil
	}
	defer stopTimer()

	launchNext := func() {
		if next < len(ips) && inFlight < maxParallelDials {
			startAttempt(ips[next])
			next++
			inFlight++
		}
	}
	armTimer := func() {
		if next < len(ips) && inFlight < maxParallelDials && timer == nil {
			timer = time.NewTimer(happyEyeballsDelay)
		}
	}

	launchNext()
	armTimer()

	for completed < len(ips) {
		var timerC <-chan time.Time
		if timer != nil {
			timerC = timer.C
		}
		select {
		case res := <-results:
			completed++
			inFlight--
			if res.err == nil {
				stopTimer()
				cancel()
				// Drain any other in-flight attempts in the background so a
				// concurrent late winner does not leak an open TCP socket.
				remaining := inFlight
				if remaining > 0 {
					go func() {
						for i := 0; i < remaining; i++ {
							if late := <-results; late.conn != nil {
								_ = late.conn.Close()
							}
						}
					}()
				}
				return res.conn, nil
			}
			lastErr = res.err
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			stopTimer()
			launchNext()
			armTimer()
		case <-timerC:
			timer = nil
			launchNext()
			armTimer()
		case <-ctx.Done():
			stopTimer()
			cancel()
			remaining := inFlight
			if remaining > 0 {
				go func() {
					for i := 0; i < remaining; i++ {
						if late := <-results; late.conn != nil {
							_ = late.conn.Close()
						}
					}
				}()
			}
			return nil, ctx.Err()
		}
	}
	return nil, lastErr
}

// relay copies bytes both ways. The first client→upstream payload (the TLS
// ClientHello) is fragmented per cfg; everything after is verbatim.
//
// clientRead is the source for client→upstream bytes (a buffered reader that
// may already hold pipelined ClientHello bytes); client is the raw connection
// used for the upstream→client direction and for closing.
func relay(clientRead io.Reader, client, upstream net.Conn, cfg config.Config) {
	var once sync.Once
	closeBoth := func() { once.Do(func() { _ = client.Close(); _ = upstream.Close() }) }

	go func() {
		// Read the whole first TLS record before fragmenting: a single Read may
		// return only part of the ClientHello, which would defeat the split. Bound
		// the read with a deadline so a stalled client cannot hang the goroutine.
		_ = client.SetReadDeadline(time.Now().Add(cfg.Timeout))
		data, rerr := readFirstRecord(clientRead)
		_ = client.SetReadDeadline(time.Time{})
		if len(data) > 0 {
			if werr := frag.WriteFirst(upstream, data, cfg.Frag, cfg.FragDelay); werr != nil {
				logRelayErr("clienthello", werr)
				closeBoth()
				return
			}
		}
		if rerr != nil {
			// A read-deadline timeout only means the client stayed silent while we
			// waited for a ClientHello — e.g. a server-speaks-first protocol
			// (SMTP/IMAP/SSH) tunneled over CONNECT, where the client sends nothing
			// until it sees the server's greeting. That is not fatal: drop the
			// fragmentation attempt and relay the rest verbatim so the tunnel
			// survives. Any other error (EOF, closed conn) ends the relay.
			var ne net.Error
			if !errors.As(rerr, &ne) || !ne.Timeout() {
				if (errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF)) && halfCloseWrite(upstream) {
					return
				}
				closeBoth()
				return
			}
		}
		if _, err := io.Copy(upstream, clientRead); err != nil {
			logRelayErr("client->upstream", err)
			closeBoth()
			return
		}
		if !halfCloseWrite(upstream) {
			closeBoth()
		}
	}()

	if _, err := io.Copy(client, upstream); err != nil {
		logRelayErr("upstream->client", err)
	}
	closeBoth()
}

type firstRead struct {
	data []byte
	err  error
}

// relayWithFallback extends relay with transparent TLS ClientHello downgrade
// retries (tls-record -> split -> none) and per-host caching: if a normal
// server/WAF rejects a fragmented ClientHello with an immediate 0-byte
// close/RST or TLS framing Fatal Alert before sending ServerHello, the proxy
// redials upstream and retries the buffered ClientHello with the next gentler
// strategy while the browser is still waiting for ServerHello.
func relayWithFallback(
	clientRead io.Reader,
	client, upstream net.Conn,
	host string,
	cfg config.Config,
	cache *fragCache,
	redial func() (net.Conn, error),
) {
	if cfg.Frag == config.FragNone || redial == nil || cache == nil {
		relay(clientRead, client, upstream, cfg)
		return
	}

	clientCh := make(chan firstRead, 1)
	go func() {
		_ = client.SetReadDeadline(time.Now().Add(cfg.Timeout))
		data, err := readFirstRecord(clientRead)
		_ = client.SetReadDeadline(time.Time{})
		clientCh <- firstRead{data: data, err: err}
	}()

	upCh := make(chan firstRead, 1)
	go func() {
		buf := make([]byte, 4096)
		n, err := upstream.Read(buf)
		upCh <- firstRead{data: buf[:n], err: err}
	}()

	select {
	case uf := <-upCh:
		// Server spoke before the client sent anything (e.g. SMTP/IMAP/SSH
		// banner) or closed immediately: bypass TLS fallback and splice verbatim.
		if len(uf.data) == 0 {
			_ = client.Close()
			_ = upstream.Close()
			<-clientCh
			return
		}
		if _, err := client.Write(uf.data); err != nil {
			_ = client.Close()
			_ = upstream.Close()
			<-clientCh
			return
		}
		_ = client.SetReadDeadline(time.Time{})
		if uf.err != nil {
			_ = client.Close()
			_ = upstream.Close()
			<-clientCh
			return
		}
		spliceAfterClientFirst(clientCh, clientRead, client, upstream, cfg)
		return

	case cf := <-clientCh:
		if len(cf.data) == 0 {
			var ne net.Error
			if cf.err != nil && errors.As(cf.err, &ne) && ne.Timeout() {
				// Quiet client (server-speaks-first that took longer than Timeout):
				// finish relaying whatever upstream sends and any later client bytes.
				spliceAfterUpstreamFirst(upCh, clientRead, client, upstream)
				return
			}
			_ = client.Close()
			_ = upstream.Close()
			<-upCh
			return
		}
		if !isTLSClientHello(cf.data) {
			// Non-TLS first payload: forward unmodified without retry logic.
			if _, err := upstream.Write(cf.data); err != nil {
				logRelayErr("clienthello", err)
				_ = client.Close()
				_ = upstream.Close()
				<-upCh
				return
			}
			spliceAfterUpstreamFirst(upCh, clientRead, client, upstream)
			return
		}

		// We have a genuine TLS ClientHello: consult or probe the host cache.
		cachedStrat, hit, release := cache.lookupOrProbe(host)
		if release != nil {
			defer release("", false)
		}
		startStrat := cfg.Frag
		if hit {
			startStrat = cachedStrat
		}
		chain := fallbackChain(startStrat)

		probeTimeout := handshakeProbeTimeout
		if cfg.Timeout > 0 && cfg.Timeout < probeTimeout {
			probeTimeout = cfg.Timeout
		}

		// Attempt 0 uses the already-dialed upstream (whose initial Read is
		// already running in upCh).
		_ = upstream.SetReadDeadline(time.Now().Add(probeTimeout))
		werr := frag.WriteFirst(upstream, cf.data, chain[0], cfg.FragDelay)
		if werr != nil {
			_ = upstream.Close()
		}
		uf := <-upCh
		_ = upstream.SetReadDeadline(time.Time{})

		if werr == nil && !isFragRejectionResponse(uf.data, uf.err) {
			if release != nil {
				release(chain[0], isTLSHandshakeReply(uf.data))
			}
			finishRelay(uf.data, uf.err, clientRead, client, upstream)
			return
		}

		// Attempt 0 was rejected (0-byte EOF/RST/timeout or TLS framing Fatal
		// Alert). Close the rejected socket and transparently retry gentler
		// strategies while the browser is still waiting for ServerHello.
		_ = upstream.Close()
		if hit {
			cache.invalidate(host)
		}
		lastAlert := uf.data

		for i := 1; i < len(chain); i++ {
			strat := chain[i]
			newUp, derr := redial()
			if derr != nil {
				log.Printf("proxy: %s fallback redial (%s) failed: %v", host, strat, derr)
				break
			}
			_ = newUp.SetReadDeadline(time.Now().Add(probeTimeout))
			if werr := frag.WriteFirst(newUp, cf.data, strat, cfg.FragDelay); werr != nil {
				_ = newUp.Close()
				continue
			}
			buf := make([]byte, 4096)
			n, rerr := newUp.Read(buf)
			_ = newUp.SetReadDeadline(time.Time{})
			got := buf[:n]

			if !isFragRejectionResponse(got, rerr) {
				confirmed := isTLSHandshakeReply(got)
				if release != nil {
					release(strat, confirmed)
				} else if confirmed {
					cache.store(host, strat)
				}
				if confirmed {
					log.Printf("proxy: %s rejected %s, succeeded with %s", host, chain[0], strat)
				}
				finishRelay(got, rerr, clientRead, client, newUp)
				return
			}
			if len(got) > 0 {
				lastAlert = got
			}
			_ = newUp.Close()
		}

		// Every strategy failed: never cache a downgrade, pass through any
		// server TLS Alert so the browser sees the real reason, then close.
		if len(lastAlert) > 0 {
			_, _ = client.Write(lastAlert)
		}
		_ = client.Close()
	}
}

func finishRelay(firstUp []byte, firstErr error, clientRead io.Reader, client, upstream net.Conn) {
	if len(firstUp) > 0 {
		if _, err := client.Write(firstUp); err != nil {
			_ = client.Close()
			_ = upstream.Close()
			return
		}
	}
	if firstErr != nil {
		_ = client.Close()
		_ = upstream.Close()
		return
	}
	spliceBidirectional(clientRead, client, upstream)
}

func spliceAfterUpstreamFirst(upCh <-chan firstRead, clientRead io.Reader, client, upstream net.Conn) {
	var once sync.Once
	closeBoth := func() { once.Do(func() { _ = client.Close(); _ = upstream.Close() }) }

	go func() {
		if _, err := io.Copy(upstream, clientRead); err != nil {
			logRelayErr("client->upstream", err)
			closeBoth()
			return
		}
		if !halfCloseWrite(upstream) {
			closeBoth()
		}
	}()

	uf := <-upCh
	if len(uf.data) > 0 {
		if _, err := client.Write(uf.data); err != nil {
			logRelayErr("upstream->client", err)
			closeBoth()
			return
		}
	}
	if uf.err == nil {
		if _, err := io.Copy(client, upstream); err != nil {
			logRelayErr("upstream->client", err)
		}
	}
	closeBoth()
}

func spliceAfterClientFirst(clientCh <-chan firstRead, clientRead io.Reader, client, upstream net.Conn, cfg config.Config) {
	var once sync.Once
	closeBoth := func() { once.Do(func() { _ = client.Close(); _ = upstream.Close() }) }

	go func() {
		cf := <-clientCh
		if len(cf.data) > 0 {
			if err := frag.WriteFirst(upstream, cf.data, cfg.Frag, cfg.FragDelay); err != nil {
				logRelayErr("clienthello", err)
				closeBoth()
				return
			}
		}
		if cf.err != nil {
			var ne net.Error
			if !errors.As(cf.err, &ne) || !ne.Timeout() {
				if errors.Is(cf.err, io.EOF) && halfCloseWrite(upstream) {
					return
				}
				closeBoth()
				return
			}
		}
		if _, err := io.Copy(upstream, clientRead); err != nil {
			logRelayErr("client->upstream", err)
			closeBoth()
			return
		}
		if !halfCloseWrite(upstream) {
			closeBoth()
		}
	}()

	if _, err := io.Copy(client, upstream); err != nil {
		logRelayErr("upstream->client", err)
	}
	closeBoth()
}

func spliceBidirectional(clientRead io.Reader, client, upstream net.Conn) {
	var once sync.Once
	closeBoth := func() { once.Do(func() { _ = client.Close(); _ = upstream.Close() }) }

	go func() {
		if _, err := io.Copy(upstream, clientRead); err != nil {
			logRelayErr("client->upstream", err)
			closeBoth()
			return
		}
		if !halfCloseWrite(upstream) {
			closeBoth()
		}
	}()

	if _, err := io.Copy(client, upstream); err != nil {
		logRelayErr("upstream->client", err)
	}
	closeBoth()
}

// halfCloseWrite propagates a clean TCP half-close (FIN) on connections that
// support it (e.g. *net.TCPConn), returning true when half-close succeeded.
// Connections without CloseWrite (such as net.Pipe in tests) return false so
// callers fall back to closing both ends.
func halfCloseWrite(c net.Conn) bool {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return true
	}
	return false
}

// tunnelPlain splices a plaintext client connection to its upstream in both
// directions until either side closes, without touching the byte stream. It
// backs plaintext HTTP Upgrade (e.g. a ws:// WebSocket handshake): once the
// client asks to switch protocols the connection stops being request/response
// pairs and becomes a raw tunnel carrying the 101 reply and all framed bytes.
// Unlike relay it does no ClientHello fragmentation — plaintext carries no TLS.
// clientRead is the buffered client reader (it may already hold pipelined bytes);
// client is the raw conn used for the upstream→client direction and for closing.
func tunnelPlain(clientRead io.Reader, client, upstream net.Conn) {
	spliceBidirectional(clientRead, client, upstream)
}

// logRelayErr logs an unexpected relay error. Ending a relay closes both
// connections, so EOF and use-of-closed-connection are the normal stop signals
// and stay silent; anything else is surfaced to aid debugging.
func logRelayErr(dir string, err error) {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return
	}
	log.Printf("proxy: relay %s: %v", dir, err)
}

// readFirstRecord reads the first TLS record (5-byte header + body) from r so
// the entire ClientHello can be fragmented atomically. For non-TLS or malformed
// input it returns whatever was read so the caller can forward it unmodified.
func readFirstRecord(r io.Reader) ([]byte, error) {
	hdr := make([]byte, 5)
	n, err := io.ReadFull(r, hdr)
	if err != nil {
		if n > 0 && hdr[0] != 0x16 {
			return hdr[:n], err
		}
		return hdr[:0], err
	}
	if hdr[0] != 0x16 { // not a TLS handshake record
		return hdr, nil
	}
	recLen := int(binary.BigEndian.Uint16(hdr[3:5]))
	if recLen == 0 || recLen > maxTLSRecord { // not a valid TLS plaintext fragment
		return hdr, nil
	}
	body := make([]byte, recLen)
	n, err = io.ReadFull(r, body)
	return append(hdr, body[:n]...), err
}

// server is the listener lifecycle shared by HTTPProxy and SOCKSProxy: it adopts
// a listener in Serve, accepts connections into the connTracker, and tears
// everything down gracefully in Close. Only the per-connection handling differs
// between the two proxies, supplied as onConn. Embed it and set onConn in the
// constructor. Every method is safe for concurrent use.
type server struct {
	mu     sync.Mutex
	ln     net.Listener
	closed bool
	track  connTracker
	onConn func(net.Conn) // per-protocol handler for one accepted connection
}

// Serve accepts connections on ln until it is closed via Close. Serve adopts ln
// (Close shuts it down) and is safe to call Close before or concurrently with
// Serve. The GUI supervisor uses Serve directly so it can bind with port
// fallback and report the actual bound address.
func (s *server) Serve(ln net.Listener) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return net.ErrClosed
	}
	s.ln = ln
	s.mu.Unlock()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		if !s.track.add(conn) { // Close is already running: don't serve a doomed conn
			_ = conn.Close()
			continue
		}
		go func() {
			defer s.track.remove(conn)
			s.onConn(conn)
		}()
	}
}

// Close stops the listener and shuts down every live connection so in-flight
// tunnels end with a clean FIN instead of dying abruptly with the process
// (which breaks a browser's HTTP/2 session carried over the tunnel). It is safe
// to call concurrently with (or before) Serve, and is idempotent.
func (s *server) Close() error {
	s.mu.Lock()
	s.closed = true
	var err error
	if s.ln != nil {
		err = s.ln.Close()
	}
	s.mu.Unlock()

	// Closing the client side wakes relay, whose closeBoth then closes the
	// upstream too; drain briefly so the teardown flushes before we return.
	s.track.closeAll()
	s.track.wait(drainTimeout)
	return err
}

// connTracker tracks live client connections so a closing proxy can shut them
// down explicitly. Closing the client conn wakes relay's io.Copy, whose
// closeBoth then tears down the matching upstream too, so tracking the client
// side alone is enough to end every tunnel with a clean FIN instead of letting
// it die abruptly with the process — an abrupt death breaks a browser's HTTP/2
// session multiplexed over the CONNECT tunnel. The zero value is ready to use;
// every method is safe for concurrent use.
type connTracker struct {
	mu      sync.Mutex
	conns   map[net.Conn]struct{}
	wg      sync.WaitGroup
	closing bool
}

// add registers a client conn. It returns false if the tracker is already
// closing (the accept-vs-Close window); the caller must then close the conn
// itself and not serve it.
func (t *connTracker) add(c net.Conn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closing {
		return false
	}
	if t.conns == nil {
		t.conns = make(map[net.Conn]struct{})
	}
	t.conns[c] = struct{}{}
	t.wg.Add(1)
	return true
}

// remove deregisters a client conn when its handler returns. It only acts on a
// conn that add accepted, so wg.Done is never called more times than wg.Add.
func (t *connTracker) remove(c net.Conn) {
	t.mu.Lock()
	if _, ok := t.conns[c]; ok {
		delete(t.conns, c)
		t.wg.Done()
	}
	t.mu.Unlock()
}

// closeAll marks the tracker closing and closes every live client conn. It is
// idempotent: a later call simply finds the surviving set (possibly empty).
func (t *connTracker) closeAll() {
	t.mu.Lock()
	t.closing = true
	for c := range t.conns {
		_ = c.Close()
	}
	t.mu.Unlock()
}

// wait blocks until every tracked handler has returned or timeout elapses,
// reporting whether it drained. Closing the conns in closeAll is what makes the
// handlers return; this just bounds the wait.
func (t *connTracker) wait(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() { t.wg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}
