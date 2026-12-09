package server

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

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

func clientIP(r *http.Request) string {
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		first := strings.TrimSpace(strings.Split(xff, ",")[0])
		if first != "" {
			return first
		}
	}
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		return xri
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}
