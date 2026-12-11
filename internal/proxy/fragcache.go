package proxy

import (
	"strings"
	"sync"
	"time"

	"github.com/vitus9988/psdns/internal/config"
)

const (
	// fragCacheTTL bounds how long a learned per-host fragmentation strategy
	// stays cached before re-probing with the user's configured strategy.
	fragCacheTTL = 10 * time.Minute

	// fragCacheMaxEntries bounds memory usage of the per-host strategy cache.
	fragCacheMaxEntries = 1024

	// probeWaitTimeout caps how long concurrent connections to a cold host wait
	// for the single probe leader to learn whether the host rejects the
	// configured fragmentation strategy. Typical wait is one ServerHello RTT
	// (15-50ms).
	probeWaitTimeout = 2 * time.Second

	// handshakeProbeTimeout bounds how long we wait for the upstream's first
	// response byte(s) after sending a fragmented ClientHello before treating it
	// as a drop/rejection and trying the next gentler strategy.
	handshakeProbeTimeout = 3 * time.Second
)

type fragEntry struct {
	strategy config.FragStrategy
	expires  time.Time
}

type probeSlot struct {
	done chan struct{}
}

// fragCache caches the most aggressive fragmentation strategy confirmed to work
// for each host, and serializes only the very first cold-host handshake so a
// browser opening many parallel sockets cannot burst rejected fragmented
// ClientHellos at a strict WAF (which can trigger temporary IP rate-limiting /
// 502 timeouts).
type fragCache struct {
	mu      sync.Mutex
	entries map[string]fragEntry
	probes  map[string]*probeSlot
}

func newFragCache() *fragCache {
	return &fragCache{
		entries: make(map[string]fragEntry),
		probes:  make(map[string]*probeSlot),
	}
}

// lookupOrProbe returns a cached strategy for host if fresh. On a cache miss,
// the first caller becomes the probe leader (release != nil) while concurrent
// callers for the same cold host wait briefly for the leader's result before
// proceeding. Callers that receive a non-nil release MUST invoke it exactly
// once; it is safe to call multiple times.
func (c *fragCache) lookupOrProbe(host string) (strategy config.FragStrategy, hit bool, release func(learned config.FragStrategy, ok bool)) {
	key := strings.ToLower(host)
	now := time.Now()

	c.mu.Lock()
	if e, ok := c.entries[key]; ok && now.Before(e.expires) {
		c.mu.Unlock()
		return e.strategy, true, nil
	}
	if slot, exists := c.probes[key]; exists {
		c.mu.Unlock()
		timer := time.NewTimer(probeWaitTimeout)
		select {
		case <-slot.done:
			timer.Stop()
		case <-timer.C:
		}
		c.mu.Lock()
		if e, ok := c.entries[key]; ok && time.Now().Before(e.expires) {
			c.mu.Unlock()
			return e.strategy, true, nil
		}
		c.mu.Unlock()
		return "", false, nil
	}

	slot := &probeSlot{done: make(chan struct{})}
	c.probes[key] = slot
	c.mu.Unlock()

	var once sync.Once
	release = func(learned config.FragStrategy, ok bool) {
		once.Do(func() {
			c.mu.Lock()
			if ok && learned != "" {
				c.storeLocked(key, learned, time.Now())
			}
			delete(c.probes, key)
			c.mu.Unlock()
			close(slot.done)
		})
	}
	return "", false, release
}

func (c *fragCache) store(host string, strategy config.FragStrategy) {
	c.mu.Lock()
	c.storeLocked(strings.ToLower(host), strategy, time.Now())
	c.mu.Unlock()
}

func (c *fragCache) invalidate(host string) {
	c.mu.Lock()
	delete(c.entries, strings.ToLower(host))
	c.mu.Unlock()
}

func (c *fragCache) storeLocked(key string, strategy config.FragStrategy, now time.Time) {
	if len(c.entries) >= fragCacheMaxEntries {
		for k, v := range c.entries {
			if !now.Before(v.expires) {
				delete(c.entries, k)
			}
		}
		for len(c.entries) >= fragCacheMaxEntries {
			soonKey, first := "", true
			var soonExp time.Time
			for k, v := range c.entries {
				if first || v.expires.Before(soonExp) {
					soonKey, soonExp, first = k, v.expires, false
				}
			}
			delete(c.entries, soonKey)
		}
	}
	c.entries[key] = fragEntry{
		strategy: strategy,
		expires:  now.Add(fragCacheTTL),
	}
}

// fallbackChain returns the progressive downgrade order starting at start.
func fallbackChain(start config.FragStrategy) []config.FragStrategy {
	switch start {
	case config.FragTLSRecord:
		return []config.FragStrategy{config.FragTLSRecord, config.FragSplit, config.FragNone}
	case config.FragSplit:
		return []config.FragStrategy{config.FragSplit, config.FragNone}
	default:
		return []config.FragStrategy{config.FragNone}
	}
}

// isTLSClientHello reports whether b looks like a TLS Handshake record (0x16)
// carrying a ClientHello message (handshake type 0x01).
func isTLSClientHello(b []byte) bool {
	return len(b) >= 6 && b[0] == 0x16 && b[5] == 0x01
}

// isTLSHandshakeReply reports whether b starts with a TLS Handshake record
// (e.g. ServerHello). Only replies passing this check are cached as a confirmed
// working downgraded strategy so blocked/tampered replies never poison the cache.
func isTLSHandshakeReply(b []byte) bool {
	return len(b) >= 5 && b[0] == 0x16
}

// isFragRejectionResponse reports whether the upstream's initial response to a
// fragmented ClientHello indicates the server/WAF rejected the fragmentation:
// either zero bytes (immediate EOF/RST/probe timeout) or a TLS Fatal Alert
// carrying a framing/handshake error code.
func isFragRejectionResponse(b []byte, _ error) bool {
	if len(b) == 0 {
		// 0 bytes returned (EOF, TCP RST, or handshake probe timeout) before
		// ServerHello indicates the server/WAF rejected the fragmented hello.
		return true
	}
	// TLS Alert record: type(1)=0x15 | version(2) | length(2) | level(1)=0x02 | desc(1)
	if len(b) >= 7 && b[0] == 0x15 && b[5] == 0x02 {
		switch b[6] {
		case 10, // unexpected_message
			20, // bad_record_mac
			22, // record_overflow
			40, // handshake_failure
			47, // illegal_parameter
			50: // decode_error
			return true
		}
	}
	return false
}
