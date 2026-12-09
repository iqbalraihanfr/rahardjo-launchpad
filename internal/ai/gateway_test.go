package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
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
