// Command loadgen fires N streaming chat requests at C concurrency and reports
// latency percentiles over the full SSE stream (until "data: [DONE]").
//
// Output (one tab-separated line):
// ok errors p50_ms p95_ms p99_ms ttfb_p50_ms ttfb_p99_ms req_per_s err_pct
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

const reqBody = `{"model":"mock","stream":true,"messages":[{"role":"user","content":"hello"}]}`

type result struct {
	total, ttfb time.Duration
	err         error
}

func main() {
	url := flag.String("url", "http://127.0.0.1:18081/v1/chat/completions", "proxy endpoint")
	c := flag.Int("c", 100, "concurrency")
	n := flag.Int("n", 500, "total requests")
	token := flag.String("token", "benchmark-token", "bearer token")
	flag.Parse()

	client := &http.Client{
		Timeout:   60 * time.Second,
		Transport: &http.Transport{MaxIdleConnsPerHost: *c, DisableCompression: true},
	}
	jobs := make(chan struct{}, *n)
	for i := 0; i < *n; i++ {
		jobs <- struct{}{}
	}
	close(jobs)

	results := make([]result, 0, *n)
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := time.Now()
	for w := 0; w < *c; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range jobs {
				r := one(client, *url, *token)
				mu.Lock()
				results = append(results, r)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)

	var totals, ttfbs []time.Duration
	errs := 0
	for _, r := range results {
		if r.err != nil {
			errs++
			if errs <= 3 {
				fmt.Fprintln(os.Stderr, "error:", r.err)
			}
			continue
		}
		totals = append(totals, r.total)
		ttfbs = append(ttfbs, r.ttfb)
	}
	ok := len(totals)
	fmt.Printf("%d\t%d\t%.1f\t%.1f\t%.1f\t%.2f\t%.2f\t%.1f\t%.2f\n",
		ok, errs, ms(pct(totals, 50)), ms(pct(totals, 95)), ms(pct(totals, 99)),
		ms(pct(ttfbs, 50)), ms(pct(ttfbs, 99)),
		float64(ok)/elapsed.Seconds(), 100*float64(errs)/float64(len(results)))
}

// one sends a request and reads the full SSE stream. It succeeds only on
// HTTP 200, at least one non-empty data chunk, and a terminating [DONE].
func one(client *http.Client, url, token string) result {
	t0 := time.Now()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(reqBody))
	if err != nil {
		return result{err: err}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := client.Do(req)
	if err != nil {
		return result{err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return result{err: fmt.Errorf("status %d", resp.StatusCode)}
	}
	var ttfb time.Duration
	chunks := 0
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		data, isData := strings.CutPrefix(line, "data: ")
		if !isData {
			continue
		}
		if data == "[DONE]" {
			if chunks == 0 {
				return result{err: fmt.Errorf("[DONE] with no data chunks")}
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			return result{total: time.Since(t0), ttfb: ttfb}
		}
		if data == "" {
			return result{err: fmt.Errorf("empty data chunk")}
		}
		if chunks == 0 {
			ttfb = time.Since(t0)
		}
		chunks++
	}
	if err := sc.Err(); err != nil {
		return result{err: err}
	}
	return result{err: fmt.Errorf("stream ended without [DONE] after %d chunks", chunks)}
}

// pct returns the nearest-rank percentile p of d (sorts d in place).
func pct(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	slices.Sort(d)
	i := int(float64(len(d))*p/100+0.5) - 1
	return d[max(0, min(i, len(d)-1))]
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
