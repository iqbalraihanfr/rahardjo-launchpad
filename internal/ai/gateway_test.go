package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOpenAIUpstreamFallbackOn503(t *testing.T) {
	var (
		mu       sync.Mutex
		attempts []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		mu.Lock()
		attempts = append(attempts, req.Model)
		mu.Unlock()

		if req.Model == "gemini-4-hydrogen" {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":503,"message":"overloaded"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ChatResponse{
			ID:      "chatcmpl-fb",
			Object:  "chat.completion",
			Created: 123,
			Model:   req.Model,
			Choices: []ChatChoice{{Index: 0, Message: ChatMessage{Role: "assistant", Content: "ok"}, FinishReason: "stop"}},
			Usage:   UsageInfo{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
		})
	}))
	defer srv.Close()

	up := &OpenAIUpstream{
		BaseURL:                srv.URL,
		APIKey:                 "test-key",
		DefaultReasoningEffort: "low",
		FallbackModels:         []string{"gemini-2.5-flash", "gemini-3-flash-preview"},
		Client:                 srv.Client(),
	}

	resp, err := up.ChatCompletion(context.Background(), ChatRequest{
		Model:    "gemini-4-hydrogen",
		Messages: []ChatMessage{{Role: "user", Content: "halo"}},
	})
	if err != nil {
		t.Fatalf("unexpected error after fallback: %v", err)
	}
	if resp.Model != "gemini-2.5-flash" {
		t.Fatalf("expected fallback model gemini-2.5-flash, got %q", resp.Model)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(attempts) != 2 || attempts[0] != "gemini-4-hydrogen" || attempts[1] != "gemini-2.5-flash" {
		t.Fatalf("unexpected attempts sequence: %#v", attempts)
	}
}

func TestOpenAIUpstreamNoFallbackOn401(t *testing.T) {
	var (
		mu       sync.Mutex
		attempts []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req ChatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		attempts = append(attempts, req.Model)
		mu.Unlock()

		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":401,"message":"invalid key"}}`))
	}))
	defer srv.Close()

	up := &OpenAIUpstream{
		BaseURL:        srv.URL,
		APIKey:         "bad-key",
		FallbackModels: []string{"gemini-2.5-flash"},
		Client:         srv.Client(),
	}

	_, err := up.ChatCompletion(context.Background(), ChatRequest{
		Model:    "gemini-4-hydrogen",
		Messages: []ChatMessage{{Role: "user", Content: "halo"}},
	})
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("expected HTTP 401 error, got %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(attempts) != 1 {
		t.Fatalf("expected 1 attempt without fallback on 401, got %d (%#v)", len(attempts), attempts)
	}
}

func TestOpenAIUpstreamCircuitBreakerSkipsCooledModel(t *testing.T) {
	var (
		mu       sync.Mutex
		attempts []string
		failH2   = true
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req ChatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		attempts = append(attempts, req.Model)
		shouldFail := failH2 && req.Model == "gemini-4-hydrogen"
		mu.Unlock()

		if shouldFail {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":503,"message":"overloaded"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(ChatResponse{
			ID:      "chatcmpl-cb",
			Model:   req.Model,
			Choices: []ChatChoice{{Index: 0, Message: ChatMessage{Role: "assistant", Content: "ok"}, FinishReason: "stop"}},
			Usage:   UsageInfo{PromptTokens: 12, CompletionTokens: 8, TotalTokens: 20},
		})
	}))
	defer srv.Close()

	now := time.Unix(1700000000, 0)
	up := &OpenAIUpstream{
		BaseURL:          srv.URL,
		APIKey:           "test-key",
		FallbackModels:   []string{"gemini-2.5-flash"},
		CooldownDuration: 60 * time.Second,
		Now:              func() time.Time { return now },
		Client:           srv.Client(),
	}

	// Req 1: Hydrogen 503 -> falls back to gemini-2.5-flash and puts Hydrogen in 60s cooldown.
	r1, err := up.ChatCompletion(context.Background(), ChatRequest{Model: "gemini-4-hydrogen", Messages: []ChatMessage{{Role: "user", Content: "hi"}}})
	if err != nil || r1.Model != "gemini-2.5-flash" {
		t.Fatalf("req1 unexpected: resp=%+v err=%v", r1, err)
	}

	// Req 2 (within 60s): skips Hydrogen completely and goes straight to gemini-2.5-flash.
	now = now.Add(30 * time.Second)
	r2, err := up.ChatCompletion(context.Background(), ChatRequest{Model: "gemini-4-hydrogen", Messages: []ChatMessage{{Role: "user", Content: "hi2"}}})
	if err != nil || r2.Model != "gemini-2.5-flash" {
		t.Fatalf("req2 unexpected: resp=%+v err=%v", r2, err)
	}

	// Req 3 (after >60s): Hydrogen recovered and is probed again.
	mu.Lock()
	failH2 = false
	mu.Unlock()
	now = now.Add(35 * time.Second)
	r3, err := up.ChatCompletion(context.Background(), ChatRequest{Model: "gemini-4-hydrogen", Messages: []ChatMessage{{Role: "user", Content: "hi3"}}})
	if err != nil || r3.Model != "gemini-4-hydrogen" {
		t.Fatalf("req3 unexpected: resp=%+v err=%v", r3, err)
	}

	mu.Lock()
	defer mu.Unlock()
	want := []string{"gemini-4-hydrogen", "gemini-2.5-flash", "gemini-2.5-flash", "gemini-4-hydrogen"}
	if strings.Join(attempts, ",") != strings.Join(want, ",") {
		t.Fatalf("expected attempts %v, got %v", want, attempts)
	}
}

func TestOpenAIUpstreamEmptyContentTriggersFailover(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req ChatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		content := "valid reply"
		if req.Model == "gemini-4-hydrogen" {
			content = "   "
		}
		_ = json.NewEncoder(w).Encode(ChatResponse{
			ID:      "chatcmpl-empty",
			Model:   req.Model,
			Choices: []ChatChoice{{Index: 0, Message: ChatMessage{Role: "assistant", Content: content}, FinishReason: "length"}},
			Usage:   UsageInfo{PromptTokens: 10, CompletionTokens: 0, TotalTokens: 10},
		})
	}))
	defer srv.Close()

	up := &OpenAIUpstream{
		BaseURL:        srv.URL,
		APIKey:         "test-key",
		FallbackModels: []string{"gemini-2.5-flash"},
		Client:         srv.Client(),
	}
	resp, err := up.ChatCompletion(context.Background(), ChatRequest{
		Model:    "gemini-4-hydrogen",
		Messages: []ChatMessage{{Role: "user", Content: "halo"}},
	})
	if err != nil || resp.Model != "gemini-2.5-flash" {
		t.Fatalf("expected failover on empty content, got resp=%+v err=%v", resp, err)
	}
}

func TestOpenAIUpstreamTimeoutTriggersFailoverAndCooldown(t *testing.T) {
	var (
		mu       sync.Mutex
		attempts []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req ChatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		attempts = append(attempts, req.Model)
		mu.Unlock()

		if req.Model == "gemini-3.7-flash" {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(350 * time.Millisecond):
			}
		}
		_ = json.NewEncoder(w).Encode(ChatResponse{
			ID:      "chatcmpl-timeout-fb",
			Model:   req.Model,
			Choices: []ChatChoice{{Index: 0, Message: ChatMessage{Role: "assistant", Content: "ok"}, FinishReason: "stop"}},
			Usage:   UsageInfo{PromptTokens: 10, CompletionTokens: 10, TotalTokens: 20},
		})
	}))
	defer srv.Close()

	now := time.Unix(1700000000, 0)
	up := &OpenAIUpstream{
		BaseURL:          srv.URL,
		APIKey:           "test-key",
		FallbackModels:   []string{"gemini-3.6-flash"},
		CooldownDuration: 60 * time.Second,
		AttemptTimeout:   120 * time.Millisecond,
		Now:              func() time.Time { return now },
		Client:           srv.Client(),
	}

	r1, err := up.ChatCompletion(context.Background(), ChatRequest{
		Model:    "gemini-3.7-flash",
		Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil || r1.Model != "gemini-3.6-flash" {
		t.Fatalf("req1 expected failover to gemini-3.6-flash, got resp=%+v err=%v", r1, err)
	}

	// Second call within cooldown skips the timed-out gemini-3.7-flash immediately.
	now = now.Add(15 * time.Second)
	r2, err := up.ChatCompletion(context.Background(), ChatRequest{
		Model:    "gemini-3.7-flash",
		Messages: []ChatMessage{{Role: "user", Content: "hi2"}},
	})
	if err != nil || r2.Model != "gemini-3.6-flash" {
		t.Fatalf("req2 expected cached skip to gemini-3.6-flash, got resp=%+v err=%v", r2, err)
	}

	mu.Lock()
	defer mu.Unlock()
	want := []string{"gemini-3.7-flash", "gemini-3.6-flash", "gemini-3.6-flash"}
	if strings.Join(attempts, ",") != strings.Join(want, ",") {
		t.Fatalf("expected attempts %v, got %v", want, attempts)
	}
}

func TestCalculateTokenCredits(t *testing.T) {
	if got := CalculateTokenCredits("gemini-2.5-flash", UsageInfo{PromptTokens: 10, CompletionTokens: 10}, 8); got != 1 {
		t.Fatalf("expected min 1 credit for tiny gemini-2.5-flash prompt, got %d", got)
	}
	if got := CalculateTokenCredits("gemini-3.5-flash-lite", UsageInfo{PromptTokens: 10, CompletionTokens: 10}, 8); got != 1 {
		t.Fatalf("expected min 1 credit for tiny gemini-3.5-flash-lite prompt, got %d", got)
	}
	if got := CalculateTokenCredits("gemini-3.6-flash", UsageInfo{PromptTokens: 10, CompletionTokens: 10}, 8); got != 2 {
		t.Fatalf("expected min 2 credits for tiny gemini-3.6-flash prompt, got %d", got)
	}
	if got := CalculateTokenCredits("gemini-4-hydrogen", UsageInfo{PromptTokens: 10, CompletionTokens: 10}, 8); got != 2 {
		t.Fatalf("expected min 2 credits for tiny hydrogen prompt, got %d", got)
	}
	// 250 prompt * 8/1000 (=2.0) + 125 completion * 24/1000 (=3.0) => 5 credits.
	if got := CalculateTokenCredits("gemini-4-hydrogen", UsageInfo{PromptTokens: 250, CompletionTokens: 125}, 8); got != 5 {
		t.Fatalf("expected 5 proportional credits, got %d", got)
	}
	// Clamped to maxReserve=8 even for large token totals.
	if got := CalculateTokenCredits("gemini-4-hydrogen", UsageInfo{PromptTokens: 2000, CompletionTokens: 2000}, 8); got != 8 {
		t.Fatalf("expected clamped maxReserve=8, got %d", got)
	}
}

func TestMarkCooldownPrunesExpiredAndCapsEntries(t *testing.T) {
	now := time.Unix(1700000000, 0)
	o := &OpenAIUpstream{CooldownDuration: time.Minute, Now: func() time.Time { return now }}
	for i := 0; i < maxCooldownEntries+50; i++ {
		o.markCooldown(fmt.Sprintf("model-%d", i))
	}
	if got := len(o.cooldownUntil); got != maxCooldownEntries {
		t.Fatalf("expected cooldown map capped at %d, got %d", maxCooldownEntries, got)
	}
	// Re-marking an existing entry at capacity still refreshes it.
	o.markCooldown("model-0")
	if _, ok := o.cooldownUntil["model-0"]; !ok {
		t.Fatalf("expected existing model-0 entry to remain tracked")
	}
	// After cooldown expiry, the next mark prunes stale entries.
	now = now.Add(2 * time.Minute)
	o.markCooldown("fresh-model")
	if got := len(o.cooldownUntil); got != 1 {
		t.Fatalf("expected expired cooldowns pruned leaving 1 entry, got %d", got)
	}
}
