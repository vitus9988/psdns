// Package proxy implements local HTTP CONNECT and SOCKS5 proxies that resolve
// targets over DoH and fragment the TLS ClientHello, bypassing both DNS and
// SNI-based HTTPS blocking for any app pointed at them.
package proxy

import (
	"net"
	"sync"
	"time"
)

// drainTimeout bounds how long Close waits for active connection handlers to
// return after their client conns have been closed. Closing a client conn wakes
// the relay io.Copy almost immediately, so this is only a safety net against a
// wedged handler; a closing proxy never blocks longer than this.
const drainTimeout = 250 * time.Millisecond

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
