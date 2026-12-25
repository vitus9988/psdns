package proxy

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/vitus9988/psdns/internal/resolver"
)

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

type dialResult struct {
	conn net.Conn
	err  error
}

// dialUpstreamTimeout resolves and dials host:port under a context bounded by
// timeout.
func dialUpstreamTimeout(res *resolver.Resolver, host, port string, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return dialUpstream(ctx, res, host, port, timeout)
}

// upstreamRedialer returns a closure that redials host:port with the same
// timeout budget, used by relayWithFallback when retrying gentler ClientHello
// fragmentation strategies.
func upstreamRedialer(res *resolver.Resolver, host, port string, timeout time.Duration) func() (net.Conn, error) {
	return func() (net.Conn, error) {
		return dialUpstreamTimeout(res, host, port, timeout)
	}
}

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

func dialOneIP(ctx context.Context, ip net.IP, port string, timeout time.Duration) (net.Conn, error) {
	d := &net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
	if err != nil {
		return nil, err
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	return conn, nil
}

// drainDialResults closes any late winning sockets from still-in-flight dial
// attempts so canceling a Happy Eyeballs race never leaks an open TCP conn.
func drainDialResults(results <-chan dialResult, remaining int) {
	if remaining <= 0 {
		return
	}
	go func() {
		for i := 0; i < remaining; i++ {
			if late := <-results; late.conn != nil {
				_ = late.conn.Close()
			}
		}
	}()
}

func dialIPs(ctx context.Context, ips []net.IP, port string, timeout time.Duration) (net.Conn, error) {
	if len(ips) == 0 {
		return nil, errors.New("no addresses to dial")
	}
	if len(ips) == 1 {
		return dialOneIP(ctx, ips[0], port, timeout)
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

	results := make(chan dialResult, len(ips))
	startAttempt := func(ip net.IP) {
		go func() {
			c, err := dialOneIP(dialCtx, ip, port, per)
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
				drainDialResults(results, inFlight)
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
			drainDialResults(results, inFlight)
			return nil, ctx.Err()
		}
	}
	return nil, lastErr
}
