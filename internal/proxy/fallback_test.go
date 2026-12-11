package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vitus9988/psdns/internal/config"
)

func buildTestClientHello(sni string) []byte {
	name := []byte(sni)
	entry := []byte{0x00, byte(len(name) >> 8), byte(len(name))}
	entry = append(entry, name...)
	snList := append([]byte{byte(len(entry) >> 8), byte(len(entry))}, entry...)
	ext := append([]byte{0x00, 0x00, byte(len(snList) >> 8), byte(len(snList))}, snList...)

	body := []byte{0x03, 0x03}
	body = append(body, make([]byte, 32)...)
	body = append(body, 0x00)
	body = append(body, 0x00, 0x02, 0x13, 0x01)
	body = append(body, 0x01, 0x00)
	body = append(body, byte(len(ext)>>8), byte(len(ext)))
	body = append(body, ext...)

	hs := []byte{0x01, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}
	hs = append(hs, body...)

	rec := []byte{0x16, 0x03, 0x01, byte(len(hs) >> 8), byte(len(hs))}
	return append(rec, hs...)
}

// fakeServerHello is a valid TLS Handshake record (0x16) so isTLSHandshakeReply
// recognises it as a real server response eligible for host caching.
var fakeServerHello = []byte{0x16, 0x03, 0x03, 0x00, 0x05, 'H', 'E', 'L', 'L', 'O'}

// startRejectingTLSUpstream stands up a TCP listener that rejects ClientHellos
// matching rejectMode:
//   - "multi-record": closes immediately (0 bytes) when the first TLS record
//     declares fewer bytes than fullPayloadLen (simulating www.saramin.co.kr
//     rejecting tls-record while accepting split/none).
//   - "decode-alert": replies with a TLS Fatal decode_error Alert on multi-record
//     ClientHellos instead of closing silently.
//   - "always": closes every connection immediately (simulating a hard-blocked host).
func startRejectingTLSUpstream(t *testing.T, fullPayloadLen int, rejectMode string) (port string, rejected *int32, accepted *int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var rejCount, accCount int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
				hdr := make([]byte, 5)
				if _, err := io.ReadFull(conn, hdr); err != nil {
					return
				}
				recLen := int(binary.BigEndian.Uint16(hdr[3:5]))
				if rejectMode == "always" {
					atomic.AddInt32(&rejCount, 1)
					return
				}
				if recLen < fullPayloadLen {
					atomic.AddInt32(&rejCount, 1)
					if rejectMode == "decode-alert" {
						// TLS Fatal Alert: decode_error (50)
						_, _ = conn.Write([]byte{0x15, 0x03, 0x03, 0x00, 0x02, 0x02, 50})
					}
					return
				}
				// Drain the rest of the single ClientHello record.
				if _, err := io.CopyN(io.Discard, conn, int64(recLen)); err != nil {
					return
				}
				atomic.AddInt32(&accCount, 1)
				_, _ = conn.Write(fakeServerHello)
			}(c)
		}
	}()
	_, p, _ := net.SplitHostPort(ln.Addr().String())
	return p, &rejCount, &accCount
}

func startTestHTTPProxy(t *testing.T, cfg config.Config, ips ...string) (*HTTPProxy, string) {
	t.Helper()
	res := orderedAResolver(t, ips...)
	p := NewHTTP(res, cfg)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	go func() { _ = p.Serve(ln) }()
	t.Cleanup(func() { _ = p.Close() })
	return p, ln.Addr().String()
}

func connectAndSendHello(t *testing.T, proxyAddr, host, port string, hello []byte) ([]byte, error) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))

	target := net.JoinHostPort(host, port)
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("CONNECT status %d", resp.StatusCode)
	}
	if _, err := conn.Write(hello); err != nil {
		return nil, err
	}
	return io.ReadAll(br)
}

func TestHTTPConnectFallbackTLSRecordToSplit(t *testing.T) {
	const host = "saramin.example.kr"
	hello := buildTestClientHello(host)
	upPort, rejected, accepted := startRejectingTLSUpstream(t, len(hello)-5, "multi-record")

	cfg := config.Default()
	cfg.Frag = config.FragTLSRecord
	cfg.Timeout = 3 * time.Second
	p, proxyAddr := startTestHTTPProxy(t, cfg, "127.0.0.1")

	// First request transparently recovers from tls-record rejection via split.
	got, err := connectAndSendHello(t, proxyAddr, host, upPort, hello)
	if err != nil {
		t.Fatalf("first CONNECT failed: %v", err)
	}
	if !bytes.Equal(got, fakeServerHello) {
		t.Fatalf("first reply = %x, want %x", got, fakeServerHello)
	}
	if r := atomic.LoadInt32(rejected); r != 1 {
		t.Fatalf("rejected = %d, want 1 (initial tls-record probe)", r)
	}

	// Host cache must now hold FragSplit so subsequent requests incur 0 rejections.
	strat, hit, rel := p.fragCache.lookupOrProbe(host)
	if rel != nil {
		rel("", false)
	}
	if !hit || strat != config.FragSplit {
		t.Fatalf("cached strategy = (%q, hit=%v), want (%q, true)", strat, hit, config.FragSplit)
	}

	got2, err := connectAndSendHello(t, proxyAddr, host, upPort, hello)
	if err != nil || !bytes.Equal(got2, fakeServerHello) {
		t.Fatalf("second CONNECT = (%x, %v), want ServerHello", got2, err)
	}
	if r := atomic.LoadInt32(rejected); r != 1 {
		t.Fatalf("second request hit rejected path: rejected = %d, want 1", r)
	}
	if a := atomic.LoadInt32(accepted); a != 2 {
		t.Fatalf("accepted = %d, want 2", a)
	}
}

func TestHTTPConnectFallbackOnTLSFatalDecodeAlert(t *testing.T) {
	const host = "alert.example.kr"
	hello := buildTestClientHello(host)
	upPort, rejected, _ := startRejectingTLSUpstream(t, len(hello)-5, "decode-alert")

	cfg := config.Default()
	cfg.Frag = config.FragTLSRecord
	cfg.Timeout = 3 * time.Second
	_, proxyAddr := startTestHTTPProxy(t, cfg, "127.0.0.1")

	got, err := connectAndSendHello(t, proxyAddr, host, upPort, hello)
	if err != nil {
		t.Fatalf("CONNECT failed: %v", err)
	}
	if !bytes.Equal(got, fakeServerHello) {
		t.Fatalf("reply = %x, want ServerHello after decode_error fallback", got)
	}
	if r := atomic.LoadInt32(rejected); r != 1 {
		t.Fatalf("rejected = %d, want 1", r)
	}
}

func TestColdHostConcurrentConnectionsProbeOnce(t *testing.T) {
	const host = "burst.example.kr"
	const workers = 8
	hello := buildTestClientHello(host)
	upPort, rejected, accepted := startRejectingTLSUpstream(t, len(hello)-5, "multi-record")

	cfg := config.Default()
	cfg.Frag = config.FragTLSRecord
	cfg.Timeout = 3 * time.Second
	_, proxyAddr := startTestHTTPProxy(t, cfg, "127.0.0.1")

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			got, err := connectAndSendHello(t, proxyAddr, host, upPort, hello)
			if err != nil {
				errs <- err
				return
			}
			if !bytes.Equal(got, fakeServerHello) {
				errs <- fmt.Errorf("reply = %x, want ServerHello", got)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent CONNECT error: %v", err)
	}
	// Only the single probe leader should ever have sent tls-record; followers
	// waited for the learned split strategy, preventing a WAF burst.
	if r := atomic.LoadInt32(rejected); r != 1 {
		t.Fatalf("rejected = %d across %d parallel cold connections, want 1", r, workers)
	}
	if a := atomic.LoadInt32(accepted); a != workers {
		t.Fatalf("accepted = %d, want %d", a, workers)
	}
}

func TestBlockedHostAllFailDoesNotCacheDowngrade(t *testing.T) {
	const host = "hardblocked.example"
	hello := buildTestClientHello(host)
	upPort, rejected, _ := startRejectingTLSUpstream(t, len(hello)-5, "always")

	cfg := config.Default()
	cfg.Frag = config.FragTLSRecord
	cfg.Timeout = 2 * time.Second
	p, proxyAddr := startTestHTTPProxy(t, cfg, "127.0.0.1")

	got, _ := connectAndSendHello(t, proxyAddr, host, upPort, hello)
	if len(got) != 0 {
		t.Fatalf("expected empty response from always-rejecting host, got %x", got)
	}
	// Tried tls-record, split, and none (3 attempts), and cached NOTHING.
	if r := atomic.LoadInt32(rejected); r != 3 {
		t.Fatalf("rejected attempts = %d, want 3 (tls-record + split + none)", r)
	}
	_, hit, rel := p.fragCache.lookupOrProbe(host)
	if rel != nil {
		rel("", false)
	}
	if hit {
		t.Fatal("all-failing host must NOT cache any downgraded strategy")
	}
}

func TestSOCKS5FallbackTLSRecordToSplit(t *testing.T) {
	const host = "socks-saramin.example.kr"
	hello := buildTestClientHello(host)
	upPort, rejected, _ := startRejectingTLSUpstream(t, len(hello)-5, "multi-record")

	cfg := config.Default()
	cfg.Frag = config.FragTLSRecord
	cfg.Timeout = 3 * time.Second
	res := orderedAResolver(t, "127.0.0.1")
	sp := NewSOCKS(res, cfg)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen socks: %v", err)
	}
	go func() { _ = sp.Serve(ln) }()
	t.Cleanup(func() { _ = sp.Close() })

	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial socks: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))

	// SOCKS5 greeting + CONNECT domain request.
	_, _ = conn.Write([]byte{0x05, 0x01, 0x00})
	greetReply := make([]byte, 2)
	if _, err := io.ReadFull(conn, greetReply); err != nil || greetReply[1] != 0x00 {
		t.Fatalf("socks greeting failed: %v %v", greetReply, err)
	}
	portNum, _ := strconv.Atoi(upPort)
	req := []byte{0x05, 0x01, 0x00, 0x03, byte(len(host))}
	req = append(req, []byte(host)...)
	req = append(req, byte(portNum>>8), byte(portNum))
	_, _ = conn.Write(req)
	connReply := make([]byte, 10)
	if _, err := io.ReadFull(conn, connReply); err != nil || connReply[1] != 0x00 {
		t.Fatalf("socks connect failed: %v %v", connReply, err)
	}

	if _, err := conn.Write(hello); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	got, err := io.ReadAll(conn)
	if err != nil || !bytes.Equal(got, fakeServerHello) {
		t.Fatalf("socks fallback reply = (%x, %v), want ServerHello", got, err)
	}
	if r := atomic.LoadInt32(rejected); r != 1 {
		t.Fatalf("rejected = %d, want 1", r)
	}
}

func TestDialUpstreamFallsBackToSystemLookupWhenDoHIPsUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())

	// DoH returns an unroutable IP (simulating split-horizon public WAN IP);
	// OS Fallback returns reachable loopback.
	res := orderedAResolver(t, "192.0.2.1")
	res.Fallback = func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("127.0.0.1")}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := dialUpstream(ctx, res, "intranet.example.corp", port, 350*time.Millisecond)
	if err != nil {
		t.Fatalf("dialUpstream should fall back to SystemLookup on unreachable DoH IP: %v", err)
	}
	_ = conn.Close()
}

func TestHTTPPlainForwardsInterim1xxBeforeFinalResponse(t *testing.T) {
	origin, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen origin: %v", err)
	}
	defer func() { _ = origin.Close() }()
	go func() {
		c, err := origin.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		br := bufio.NewReader(c)
		if _, err := http.ReadRequest(br); err != nil {
			return
		}
		_, _ = io.WriteString(c, "HTTP/1.1 103 Early Hints\r\nLink: </style.css>; rel=preload\r\n\r\n")
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\nDONE")
	}()
	_, port, _ := net.SplitHostPort(origin.Addr().String())

	cfg := config.Default()
	cfg.Timeout = 3 * time.Second
	_, proxyAddr := startTestHTTPProxy(t, cfg, "127.0.0.1")

	conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	reqLine := fmt.Sprintf("GET http://early.example:%s/ HTTP/1.1\r\nHost: early.example:%s\r\nConnection: close\r\n\r\n", port, port)
	if _, err := io.WriteString(conn, reqLine); err != nil {
		t.Fatalf("write request: %v", err)
	}
	br := bufio.NewReader(conn)
	r1, err := http.ReadResponse(br, nil)
	if err != nil || r1.StatusCode != http.StatusEarlyHints {
		t.Fatalf("first response = (%v, %v), want 103 Early Hints", r1, err)
	}
	_ = r1.Body.Close()

	r2, err := http.ReadResponse(br, nil)
	if err != nil || r2.StatusCode != http.StatusOK {
		t.Fatalf("final response = (%v, %v), want 200 OK", r2, err)
	}
	body, _ := io.ReadAll(r2.Body)
	_ = r2.Body.Close()
	if string(body) != "DONE" {
		t.Fatalf("body = %q, want DONE", body)
	}
}

func TestRelayHalfClosePreservesUpstreamResponse(t *testing.T) {
	// Real TCP listener that reads until client FIN (EOF), then sends its reply.
	origin, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = origin.Close() }()
	go func() {
		c, err := origin.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		got, _ := io.ReadAll(c)
		if string(got) == "PING" {
			_, _ = io.WriteString(c, "PONG-AFTER-HALFCLOSE")
		}
	}()
	_, port, _ := net.SplitHostPort(origin.Addr().String())

	cfg := config.Default()
	cfg.Frag = config.FragNone
	cfg.Timeout = 2 * time.Second
	_, proxyAddr := startTestHTTPProxy(t, cfg, "127.0.0.1")

	rawConn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer func() { _ = rawConn.Close() }()
	_ = rawConn.SetDeadline(time.Now().Add(3 * time.Second))

	target := net.JoinHostPort("halfclose.example", port)
	_, _ = fmt.Fprintf(rawConn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	br := bufio.NewReader(rawConn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT failed: %v %v", resp, err)
	}

	_, _ = io.WriteString(rawConn, "PING")
	_ = rawConn.(*net.TCPConn).CloseWrite() // half-close client write side

	reply, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("read after half-close: %v", err)
	}
	if string(reply) != "PONG-AFTER-HALFCLOSE" {
		t.Fatalf("reply = %q, want PONG-AFTER-HALFCLOSE", reply)
	}
}

func TestFragCacheEvictionAndHelpers(t *testing.T) {
	c := newFragCache()
	now := time.Now()
	c.mu.Lock()
	for i := 0; i < fragCacheMaxEntries; i++ {
		exp := now.Add(time.Minute)
		if i == 0 {
			exp = now.Add(-time.Second) // expired
		}
		c.entries[fmt.Sprintf("h-%d", i)] = fragEntry{strategy: config.FragSplit, expires: exp}
	}
	c.storeLocked("new-1", config.FragNone, now)
	if len(c.entries) > fragCacheMaxEntries {
		t.Fatalf("cache size = %d, exceeded cap %d", len(c.entries), fragCacheMaxEntries)
	}
	// Fill again with all live entries to exercise soonest-expiry eviction.
	c.entries["h-1"] = fragEntry{strategy: config.FragSplit, expires: now.Add(time.Second)}
	c.storeLocked("new-2", config.FragNone, now)
	c.mu.Unlock()

	if len(c.entries) > fragCacheMaxEntries {
		t.Fatalf("cache size after live eviction = %d, exceeded cap", len(c.entries))
	}

	if got := fallbackChain(config.FragTLSRecord); len(got) != 3 || got[1] != config.FragSplit || got[2] != config.FragNone {
		t.Fatalf("fallbackChain(tls-record) = %v", got)
	}
	if got := fallbackChain(config.FragSplit); len(got) != 2 || got[1] != config.FragNone {
		t.Fatalf("fallbackChain(split) = %v", got)
	}
	if got := fallbackChain(config.FragNone); len(got) != 1 || got[0] != config.FragNone {
		t.Fatalf("fallbackChain(none) = %v", got)
	}

	for _, desc := range []byte{10, 20, 22, 40, 47, 50} {
		alert := []byte{0x15, 0x03, 0x03, 0x00, 0x02, 0x02, desc}
		if !isFragRejectionResponse(alert, nil) {
			t.Errorf("fatal alert %d must count as rejection", desc)
		}
	}
	// Non-fatal warning alert (level 1) or unknown alert is not a frag rejection.
	if isFragRejectionResponse([]byte{0x15, 0x03, 0x03, 0x00, 0x02, 0x01, 50}, nil) {
		t.Error("warning alert must not count as rejection")
	}
	if isFragRejectionResponse(fakeServerHello, nil) {
		t.Error("ServerHello must not count as rejection")
	}
}
