package server

import (
	"strconv"
	"testing"
	"time"
)

func TestRateLimiterStaysAtCapacity(t *testing.T) {
	lim := NewRateLimiter(1, time.Minute)
	now := time.Unix(1700000000, 0)
	for i := 0; i < maxRateBuckets; i++ {
		lim.buckets[strconv.Itoa(i)] = rateBucket{count: 1, reset: now.Add(time.Minute)}
	}
	if !lim.Allow("new-client", now) || len(lim.buckets) != maxRateBuckets {
		t.Fatalf("expected admission at capacity (%d buckets), got %d buckets", maxRateBuckets, len(lim.buckets))
	}
}
