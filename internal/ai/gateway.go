package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type ChatRequest struct {
	Model               string        `json:"model"`
	Messages            []ChatMessage `json:"messages"`
	MaxTokens           int           `json:"max_tokens,omitempty"`
	MaxCompletionTokens int           `json:"max_completion_tokens,omitempty"`
	Temperature         *float64      `json:"temperature,omitempty"`
	ReasoningEffort     string        `json:"reasoning_effort,omitempty"`
}

type UsageInfo struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type ChatChoice struct {
	Index        int         `json:"index"`
	Message      ChatMessage `json:"message"`
	FinishReason string      `json:"finish_reason"`
}

type ChatResponse struct {
	ID      string       `json:"id"`
	Object  string       `json:"object"`
	Created int64        `json:"created"`
	Model   string       `json:"model"`
	Choices []ChatChoice `json:"choices"`
	Usage   UsageInfo    `json:"usage"`
}

type Upstream interface {
	Name() string
	ChatCompletion(ctx context.Context, req ChatRequest) (ChatResponse, error)
}

// MockUpstream provides deterministic Rp0 OpenAI-compatible responses for local demos & concurrency tests.
type MockUpstream struct {
	AllowSimulatedFailure bool
}

func (m *MockUpstream) Name() string { return "mock-local" }

func (m *MockUpstream) ChatCompletion(_ context.Context, req ChatRequest) (ChatResponse, error) {
	if len(req.Messages) == 0 {
		return ChatResponse{}, errors.New("messages must not be empty")
	}
	var lastText string
	var totalWords int
	for _, msg := range req.Messages {
		lastText = strings.TrimSpace(msg.Content)
		totalWords += len(strings.Fields(msg.Content))
	}
	if m.AllowSimulatedFailure && strings.Contains(lastText, "[SIMULATE_UPSTREAM_ERROR]") {
		return ChatResponse{}, errors.New("simulated upstream outage (502)")
	}
	model := req.Model
	if strings.TrimSpace(model) == "" {
		model = "gpt-4o-mini"
	}
	reply := fmt.Sprintf("Launchpad Gateway (%s mock Rp0): received %d word(s). Atomic credit reserve->settle verified; no external paid API was called.", model, totalWords)
	promptTokens := totalWords*2 + 8
	compTokens := 22
	return ChatResponse{
		ID:      fmt.Sprintf("chatcmpl-rlp-%d", time.Now().UnixNano()),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   model,
		Choices: []ChatChoice{
			{
				Index:        0,
				Message:      ChatMessage{Role: "assistant", Content: reply},
				FinishReason: "stop",
			},
		},
		Usage: UsageInfo{
			PromptTokens:     promptTokens,
			CompletionTokens: compTokens,
			TotalTokens:      promptTokens + compTokens,
		},
	}, nil
}

// OpenAIUpstream forwards chat completion requests to an explicitly configured OpenAI-compatible API.
type OpenAIUpstream struct {
	BaseURL                string
	APIKey                 string
	DefaultReasoningEffort string
	Client                 *http.Client
}

func (o *OpenAIUpstream) Name() string { return "openai-compatible" }

func (o *OpenAIUpstream) ChatCompletion(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	if strings.TrimSpace(req.ReasoningEffort) == "" && strings.TrimSpace(o.DefaultReasoningEffort) != "" {
		req.ReasoningEffort = strings.TrimSpace(o.DefaultReasoningEffort)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return ChatResponse{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(o.BaseURL, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return ChatResponse{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+o.APIKey)

	client := o.Client
	if client == nil {
		client = &http.Client{Timeout: 45 * time.Second}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("upstream request: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return ChatResponse{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ChatResponse{}, fmt.Errorf("upstream HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out ChatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return ChatResponse{}, fmt.Errorf("decode upstream response: %w", err)
	}
	return out, nil
}
