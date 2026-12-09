package server

import (
	"net"
	"net/http"
	"net/netip"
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
	if ip, err := netip.ParseAddr(key); err == nil {
		ip = ip.Unmap()
		if ip.Is6() {
			prefix, _ := ip.Prefix(64)
			key = prefix.String()
		} else {
			key = ip.String()
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[key]
	l.ops++
	if l.ops%256 == 0 || (!ok && len(l.buckets) >= maxRateBuckets) {
		for k, b := range l.buckets {
			if !now.Before(b.reset) {
				delete(l.buckets, k)
			}
		}
	}

	if !ok && len(l.buckets) >= maxRateBuckets {
		var victim string
		var earliestReset time.Time
		found := false
		for k, existing := range l.buckets {
			if existing.count < l.maxHits {
				victim = k
				break
			}
			if !found || existing.reset.Before(earliestReset) {
				victim, earliestReset, found = k, existing.reset, true
			}
		}
		// A client that can fill the table already has a per-IP budget for each bucket.
		// If all budgets are exhausted, reclaim the bucket closest to expiry.
		delete(l.buckets, victim)
	}
	if !ok || !now.Before(b.reset) {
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
		for i := len(parts) - 1; i >= 0; i-- {
			ip := net.ParseIP(strings.TrimSpace(parts[i]))
			if ip.IsGlobalUnicast() && !ip.IsPrivate() {
				return ip.String()
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}
