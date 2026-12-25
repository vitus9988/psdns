package proxy

import (
	"bufio"
	"encoding/binary"
	"io"
	"log"
	"net"
	"strconv"

	"github.com/vitus9988/psdns/internal/config"
	"github.com/vitus9988/psdns/internal/resolver"
)

// SOCKSProxy is a minimal SOCKS5 proxy (no-auth, CONNECT only) with SNI-bypass.
// The listener lifecycle (Serve, Close) is the embedded server; only handle is
// SOCKS-specific.
type SOCKSProxy struct {
	server
	res       *resolver.Resolver
	cfg       config.Config
	fragCache *fragCache
}

// NewSOCKS creates a SOCKS5 proxy.
func NewSOCKS(res *resolver.Resolver, cfg config.Config) *SOCKSProxy {
	p := &SOCKSProxy{res: res, cfg: cfg, fragCache: newFragCache()}
	p.onConn = p.handle
	return p
}

// ListenAndServe binds cfg.SocksListen and serves until the listener is closed.
// It is the CLI entry point and keeps strict single-port behavior (no fallback).
// It is safe to call Close concurrently, including before the listener is bound.
func (p *SOCKSProxy) ListenAndServe() error {
	ln, err := net.Listen("tcp", p.cfg.SocksListen)
	if err != nil {
		return err
	}
	return p.Serve(ln)
}

func (p *SOCKSProxy) handle(client net.Conn) {
	br := bufio.NewReader(client)
	host, port, ok := socksHandshake(client, br)
	if !ok {
		_ = client.Close()
		return
	}

	upstream, err := dialUpstreamTimeout(p.res, host, port, p.cfg.Timeout)
	if err != nil {
		log.Printf("socks: dial %s:%s failed: %v", host, port, err)
		reply(client, 0x05) // connection refused
		_ = client.Close()
		return
	}

	reply(client, 0x00) // succeeded
	redial := upstreamRedialer(p.res, host, port, p.cfg.Timeout)
	relayWithFallback(br, client, upstream, host, p.cfg, p.fragCache, redial)
}

// socksHandshake completes the SOCKS5 no-auth greeting and CONNECT request
// header, returning the requested target host and port. On failure it writes
// the appropriate SOCKS5 error reply (when applicable) and returns ok=false.
func socksHandshake(client net.Conn, br *bufio.Reader) (host, port string, ok bool) {
	// Greeting: VER, NMETHODS, METHODS...
	ver, err := br.ReadByte()
	if err != nil || ver != 0x05 {
		return "", "", false
	}
	nMethods, err := br.ReadByte()
	if err != nil {
		return "", "", false
	}
	if _, err := io.CopyN(io.Discard, br, int64(nMethods)); err != nil {
		return "", "", false
	}
	// Select "no authentication required".
	if _, err := client.Write([]byte{0x05, 0x00}); err != nil {
		return "", "", false
	}

	// Request: VER, CMD, RSV, ATYP, ADDR, PORT
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(br, hdr); err != nil {
		return "", "", false
	}
	if hdr[0] != 0x05 || hdr[1] != 0x01 { // CONNECT only
		reply(client, 0x07) // command not supported
		return "", "", false
	}

	host, ok = readAddr(br, hdr[3])
	if !ok {
		reply(client, 0x08) // address type not supported
		return "", "", false
	}
	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(br, portBuf); err != nil {
		return "", "", false
	}
	port = strconv.Itoa(int(binary.BigEndian.Uint16(portBuf)))
	return host, port, true
}

// readAddr reads a SOCKS5 address of the given ATYP and returns it as a host
// string (IP literal or domain name).
func readAddr(br *bufio.Reader, atyp byte) (string, bool) {
	switch atyp {
	case 0x01: // IPv4
		b := make([]byte, 4)
		if _, err := io.ReadFull(br, b); err != nil {
			return "", false
		}
		return net.IP(b).String(), true
	case 0x03: // domain name
		l, err := br.ReadByte()
		if err != nil {
			return "", false
		}
		b := make([]byte, int(l))
		if _, err := io.ReadFull(br, b); err != nil {
			return "", false
		}
		return string(b), true
	case 0x04: // IPv6
		b := make([]byte, 16)
		if _, err := io.ReadFull(br, b); err != nil {
			return "", false
		}
		return net.IP(b).String(), true
	default:
		return "", false
	}
}

// reply writes a SOCKS5 reply with the given status and a zero BND address.
func reply(w io.Writer, status byte) {
	_, _ = w.Write([]byte{0x05, status, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
}
