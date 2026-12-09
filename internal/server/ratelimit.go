package server

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// maxRateBuckets caps tracked keys so a spoofed-IP flood cannot exhaust memory on a 256m container.
const maxRateBuckets = 10000

type rateBucket struct {
	count int
	reset time.Time
}

// RateLimiter provides simple per-IP fixed-window limiting with stale entry pruning.
type RateLimiter struct {
	mu      sync.Mutex
	window  time.Duration
	maxHits int
	buckets map[string]rateBucket
	ops     int
}

func NewRateLimiter(maxHits int, window time.Duration) *RateLimiter {
	return &RateLimiter{
		window:  window,
		maxHits: maxHits,
		buckets: make(map[string]rateBucket),
	}
}

func (l *RateLimiter) Allow(key string, now time.Time) bool {
	if l == nil || l.maxHits <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	l.ops++
	if l.ops%256 == 0 {
		for k, b := range l.buckets {
			if now.After(b.reset) {
				delete(l.buckets, k)
			}
		}
	}

	b, ok := l.buckets[key]
	if !ok && len(l.buckets) >= maxRateBuckets {
		for k, eb := range l.buckets {
			if now.After(eb.reset) {
				delete(l.buckets, k)
			}
		}
		// Still full: evict arbitrary buckets instead of rejecting, so a flood of distinct
		// clients cannot lock every new visitor out while memory stays bounded.
		for k := range l.buckets {
			if len(l.buckets) < maxRateBuckets {
				break
			}
			delete(l.buckets, k)
		}
	}
	if !ok || now.After(b.reset) {
		l.buckets[key] = rateBucket{count: 1, reset: now.Add(l.window)}
		return true
	}
	if b.count >= l.maxHits {
		return false
	}
	b.count++
	l.buckets[key] = b
	return true
}

// clientIP returns the rightmost public X-Forwarded-For hop, which is the address the edge
// proxy (Coolify Traefik) appended, then falls back to RemoteAddr. Production DNS points
// straight at Traefik, so client-supplied CF-Connecting-IP, X-Real-IP and leftmost XFF
// entries are never trusted.
// shortcut: assumes one trusted proxy hop; if Cloudflare proxying is enabled later, key on
// CF-Connecting-IP only after checking the peer is a Cloudflare edge address.
func clientIP(r *http.Request) string {
	if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
		parts := strings.Split(strings.Join(xff, ","), ",")
		var fallback net.IP
		for i := len(parts) - 1; i >= 0; i-- {
			ip := net.ParseIP(strings.TrimSpace(parts[i]))
			if ip == nil {
				continue
			}
			if fallback == nil {
				fallback = ip
			}
			if !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !ip.IsUnspecified() {
				return ip.String()
			}
		}
		if fallback != nil {
			return fallback.String()
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}
