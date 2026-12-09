package main

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAuth(t *testing.T) {
	p := httptest.NewServer(newProxy("http://127.0.0.1:1", "benchmark-token", http.DefaultClient))
	defer p.Close()
	for _, h := range []string{"", "Bearer ", "Bearer wrong", "benchmark-token", "Basic benchmark-token"} {
		req, _ := http.NewRequest(http.MethodPost, p.URL+"/v1/chat/completions", strings.NewReader("{}"))
		if h != "" {
			req.Header.Set("Authorization", h)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("auth %q: got %d, want 401", h, resp.StatusCode)
		}
	}
}

// The first chunk must reach the client while upstream is still holding the
// stream open; a buffering proxy would deadlock here and hit the timeout.
func TestStreamsWithoutBuffering(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: first\n\n"))
		w.(http.Flusher).Flush()
		<-release
		w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer up.Close()
	p := httptest.NewServer(newProxy(up.URL, "benchmark-token", &http.Client{Timeout: 5 * time.Second}))
	defer p.Close()

	req, _ := http.NewRequest(http.MethodPost, p.URL+"/v1/chat/completions", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer benchmark-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	sc := bufio.NewScanner(resp.Body)
	got := make(chan string, 1)
	go func() { sc.Scan(); got <- sc.Text() }()
	select {
	case line := <-got:
		if line != "data: first" {
			t.Fatalf("first line = %q", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first chunk was buffered")
	}
	close(release)
}
