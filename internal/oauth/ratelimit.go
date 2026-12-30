package oauth

import (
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

// Allow consumes one token for key and reports whether the request is permitted.
// When denied, retryAfter indicates how long the caller should wait before retrying.
func (l *IPRateLimiter) Allow(key string) (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	if key == "" {
		key = "unknown"
	}

	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.maxEntries {
			l.evictLocked(now)
		}
		b = &tokenBucket{
			tokens:   l.burst,
			lastSeen: now,
		}
		l.buckets[key] = b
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
	wait := time.Duration((needed / l.refillPerSec) * float64(time.Second))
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

// ClientIP extracts the caller IP address from r. Proxy headers (CF-Connecting-IP, X-Forwarded-For)
// are only consulted when trustProxy is true.
func ClientIP(r *http.Request, trustProxy bool) string {
	if r == nil {
		return ""
	}
	if trustProxy {
		if ip := parseHeaderIP(r.Header.Get("CF-Connecting-IP")); ip != "" {
			return ip
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			first, _, _ := strings.Cut(xff, ",")
			if ip := parseHeaderIP(first); ip != "" {
				return ip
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
	return addr.String()
}
