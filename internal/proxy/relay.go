package proxy

import (
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"github.com/vitus9988/psdns/internal/config"
	"github.com/vitus9988/psdns/internal/frag"
)

// maxTLSRecord is the maximum TLS plaintext fragment length (RFC 8446 §5.1).
const maxTLSRecord = 16384

type firstRead struct {
	data []byte
	err  error
}

func newCloseBoth(client, upstream net.Conn) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = client.Close()
			_ = upstream.Close()
		})
	}
}

func copyClientToUpstream(upstream net.Conn, clientRead io.Reader, closeBoth func()) {
	if _, err := io.Copy(upstream, clientRead); err != nil {
		logRelayErr("client->upstream", err)
		closeBoth()
		return
	}
	if !halfCloseWrite(upstream) {
		closeBoth()
	}
}

// forwardFirstAndCopyClient writes the first client record (fragmented per cfg)
// and then relays the remainder of clientRead to upstream.
func forwardFirstAndCopyClient(upstream net.Conn, clientRead io.Reader, first firstRead, cfg config.Config, closeBoth func()) {
	if len(first.data) > 0 {
		if werr := frag.WriteFirst(upstream, first.data, cfg.Frag, cfg.FragDelay); werr != nil {
			logRelayErr("clienthello", werr)
			closeBoth()
			return
		}
	}
	if first.err != nil {
		// A read-deadline timeout only means the client stayed silent while we
		// waited for a ClientHello — e.g. a server-speaks-first protocol
		// (SMTP/IMAP/SSH) tunneled over CONNECT, where the client sends nothing
		// until it sees the server's greeting. That is not fatal: drop the
		// fragmentation attempt and relay the rest verbatim so the tunnel
		// survives. Any other error (EOF, closed conn) ends the relay.
		var ne net.Error
		if !errors.As(first.err, &ne) || !ne.Timeout() {
			if (errors.Is(first.err, io.EOF) || errors.Is(first.err, io.ErrUnexpectedEOF)) && halfCloseWrite(upstream) {
				return
			}
			closeBoth()
			return
		}
	}
	copyClientToUpstream(upstream, clientRead, closeBoth)
}

// relay copies bytes both ways. The first client→upstream payload (the TLS
// ClientHello) is fragmented per cfg; everything after is verbatim.
//
// clientRead is the source for client→upstream bytes (a buffered reader that
// may already hold pipelined ClientHello bytes); client is the raw connection
// used for the upstream→client direction and for closing.
func relay(clientRead io.Reader, client, upstream net.Conn, cfg config.Config) {
	closeBoth := newCloseBoth(client, upstream)

	go func() {
		// Read the whole first TLS record before fragmenting: a single Read may
		// return only part of the ClientHello, which would defeat the split. Bound
		// the read with a deadline so a stalled client cannot hang the goroutine.
		_ = client.SetReadDeadline(time.Now().Add(cfg.Timeout))
		data, rerr := readFirstRecord(clientRead)
		_ = client.SetReadDeadline(time.Time{})
		forwardFirstAndCopyClient(upstream, clientRead, firstRead{data: data, err: rerr}, cfg, closeBoth)
	}()

	if _, err := io.Copy(client, upstream); err != nil {
		logRelayErr("upstream->client", err)
	}
	closeBoth()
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

		relayTLSWithFallback(cf.data, upCh, clientRead, client, upstream, host, cfg, cache, redial)
	}
}

func relayTLSWithFallback(
	clientHello []byte,
	upCh <-chan firstRead,
	clientRead io.Reader,
	client, upstream net.Conn,
	host string,
	cfg config.Config,
	cache *fragCache,
	redial func() (net.Conn, error),
) {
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
	werr := frag.WriteFirst(upstream, clientHello, chain[0], cfg.FragDelay)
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
		if werr := frag.WriteFirst(newUp, clientHello, strat, cfg.FragDelay); werr != nil {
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
	closeBoth := newCloseBoth(client, upstream)
	go copyClientToUpstream(upstream, clientRead, closeBoth)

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
	closeBoth := newCloseBoth(client, upstream)

	go func() {
		forwardFirstAndCopyClient(upstream, clientRead, <-clientCh, cfg, closeBoth)
	}()

	if _, err := io.Copy(client, upstream); err != nil {
		logRelayErr("upstream->client", err)
	}
	closeBoth()
}

func spliceBidirectional(clientRead io.Reader, client, upstream net.Conn) {
	closeBoth := newCloseBoth(client, upstream)
	go copyClientToUpstream(upstream, clientRead, closeBoth)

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
