package main

import (
	"testing"
	"time"
)

func TestPct(t *testing.T) {
	d := make([]time.Duration, 100)
	for i := range d {
		d[i] = time.Duration(100-i) * time.Millisecond
	}
	for p, want := range map[float64]time.Duration{50: 50 * time.Millisecond, 95: 95 * time.Millisecond, 99: 99 * time.Millisecond, 100: 100 * time.Millisecond} {
		if got := pct(d, p); got != want {
			t.Errorf("p%v = %v, want %v", p, got, want)
		}
	}
	if pct(nil, 50) != 0 {
		t.Error("empty slice should yield 0")
	}
}
