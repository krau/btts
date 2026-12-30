package oauth

import (
	"math"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const defaultMaxLimiterBuckets = 4096

type tokenBucket struct {
	tokens   float64
	lastSeen time.Time
}

// IPRateLimiter is a bounded-memory per-IP token bucket limiter.
// Non-loopback IPv6 addresses are normalized to their /64 prefix for bucket keying.
type IPRateLimiter struct {
	mu           sync.Mutex
	burst        float64
	refillPerSec float64
	maxEntries   int
	buckets      map[string]*tokenBucket
	now          func() time.Time
}

// NewIPRateLimiter creates a per-IP token bucket limiter with the given burst size and refill rate.
func NewIPRateLimiter(burst int, refillPerSec float64) *IPRateLimiter {
	if burst < 1 {
		burst = 1
	}
	if refillPerSec <= 0 {
		refillPerSec = 1.0 / 60.0
	}
	return &IPRateLimiter{
		burst:        float64(burst),
		refillPerSec: refillPerSec,
		maxEntries:   defaultMaxLimiterBuckets,
		buckets:      make(map[string]*tokenBucket),
		now:          time.Now,
	}
}

// IsLimited reports whether key is currently exhausted without consuming a token.
// Use this to block throttled callers before executing expensive verification or DB queries.
func (l *IPRateLimiter) IsLimited(key string) (bool, time.Duration) {
	if l == nil {
		return false, 0
	}
	k := rateLimitKey(key)

	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()

	b, ok := l.buckets[k]
	if !ok {
		return false, 0
	}
	elapsed := now.Sub(b.lastSeen).Seconds()
	tokens := b.tokens
	if elapsed > 0 {
		tokens = min(l.burst, tokens+elapsed*l.refillPerSec)
	}
	if tokens >= 1 {
		return false, 0
	}
	needed := 1 - tokens
	wait := time.Duration(math.Ceil((needed / l.refillPerSec) * float64(time.Second)))
	return true, max(wait, time.Second)
}

// Allow consumes one token for key and reports whether the request is permitted.
// When denied, retryAfter indicates how long the caller should wait before retrying.
func (l *IPRateLimiter) Allow(key string) (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	k := rateLimitKey(key)

	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()

	b, ok := l.buckets[k]
	if !ok {
		if len(l.buckets) >= l.maxEntries {
			l.evictLocked(now)
		}
		b = &tokenBucket{
			tokens:   l.burst,
			lastSeen: now,
		}
		l.buckets[k] = b
	} else {
		elapsed := now.Sub(b.lastSeen).Seconds()
		if elapsed > 0 {
			b.tokens = min(l.burst, b.tokens+elapsed*l.refillPerSec)
		}
		b.lastSeen = now
	}

	if b.tokens >= 1 {
		b.tokens -= 1
		return true, 0
	}

	needed := 1 - b.tokens
	wait := time.Duration(math.Ceil((needed / l.refillPerSec) * float64(time.Second)))
	return false, max(wait, time.Second)
}

func (l *IPRateLimiter) evictLocked(now time.Time) {
	const idleEvict = 10 * time.Minute
	for k, b := range l.buckets {
		if now.Sub(b.lastSeen) >= idleEvict {
			delete(l.buckets, k)
		}
	}
	if len(l.buckets) < l.maxEntries {
		return
	}
	var oldestKey string
	var oldestTime time.Time
	first := true
	for k, b := range l.buckets {
		if first || b.lastSeen.Before(oldestTime) {
			oldestKey = k
			oldestTime = b.lastSeen
			first = false
		}
	}
	if oldestKey != "" {
		delete(l.buckets, oldestKey)
	}
}

// RetryAfterSeconds rounds retryAfter up to whole seconds (minimum 1) so
// Retry-After never advertises a retry before a token is available.
func RetryAfterSeconds(d time.Duration) int {
	if d <= 0 {
		return 1
	}
	return max(1, int(math.Ceil(d.Seconds())))
}

// rateLimitKey normalizes non-loopback IPv6 addresses to their /64 prefix so
// clients with a /64 allocation cannot bypass limits by rotating host bits.
func rateLimitKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "unknown"
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return s
	}
	addr = addr.Unmap()
	if addr.Is6() && !addr.IsLoopback() {
		return netip.PrefixFrom(addr, 64).Masked().String()
	}
	return addr.String()
}

// isTrustedProxyPeer reports whether remoteAddr belongs to a local/private reverse proxy
// (loopback, RFC1918/ULA private, or link-local), preventing direct internet callers from
// spoofing CF-Connecting-IP or X-Forwarded-* headers even when trustProxy is enabled.
func isTrustedProxyPeer(remoteAddr string) bool {
	s := strings.TrimSpace(remoteAddr)
	if s == "" {
		return false
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast()
}

// ClientIP extracts the caller IP address from r. Proxy headers (CF-Connecting-IP, X-Forwarded-For)
// are consulted only when trustProxy is true AND the TCP peer is a local/private reverse proxy.
// For X-Forwarded-For, the rightmost valid IP (appended by the trusted edge proxy) is preferred.
func ClientIP(r *http.Request, trustProxy bool) string {
	if r == nil {
		return ""
	}
	if trustProxy && isTrustedProxyPeer(r.RemoteAddr) {
		if ip := parseHeaderIP(r.Header.Get("CF-Connecting-IP")); ip != "" {
			return ip
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				if ip := parseHeaderIP(parts[i]); ip != "" {
					return ip
				}
			}
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func parseHeaderIP(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return ""
	}
	return addr.Unmap().String()
}
