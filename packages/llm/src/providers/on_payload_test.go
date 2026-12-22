package providers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	src "ycode/packages/llm/src"
)

// The agent only ever uses the StreamSimple path, so every simple-options
// builder has to hand OnPayload on.
func TestSimpleOptionsForwardOnPayload(t *testing.T) {
	base := src.StreamOptions{OnPayload: func(any) any { return "replaced" }}
	simple := &src.SimpleStreamOptions{StreamOptions: base}
	thinking := &src.SimpleStreamOptions{StreamOptions: base, Reasoning: src.High}
	model := src.Model[src.Api]{ID: "m", MaxTokens: 1000}
	adaptive := src.Model[src.Api]{ID: "claude-opus-4-6", MaxTokens: 1000}

	type hook = func(interface{}, src.Model[src.Api]) (interface{}, error)
	for name, fn := range map[string]hook{
		"bedrock":            bedrockOptionsFromBase(base).OnPayload,
		"anthropic":          buildAnthropicSimpleOptions(model, simple, "").OnPayload,
		"anthropic budget":   buildAnthropicSimpleOptions(model, thinking, "").OnPayload,
		"anthropic adaptive": buildAnthropicSimpleOptions(adaptive, thinking, "").OnPayload,
		"azure":              buildAzureOpenAIResponsesSimpleOptions(model, simple).OnPayload,
		"google":             googleOptionsFromStreamOptions(base).OnPayload,
		"vertex":             vertexOptionsFromStreamOptions(base, googleOptionsFromStreamOptions(base)).OnPayload,
		"codex":              buildOpenAICodexResponsesSimpleOptions(model, simple).OnPayload,
		"completions":        buildOpenAICompletionsSimpleOptions(simple).OnPayload,
		"responses":          buildOpenAIResponsesSimpleOptions(simple).OnPayload,
	} {
		if fn == nil {
			t.Errorf("%s drops OnPayload", name)
			continue
		}
		if out, err := fn("original", model); err != nil || out != "replaced" {
			t.Errorf("%s: %v, %v", name, out, err)
		}
	}
}

// Mistral builds its options inline, so check what it sends.
func TestStreamSimpleMistralForwardsOnPayload(t *testing.T) {
	bodies := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		select {
		case bodies <- string(b):
		default:
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	model := src.Model[src.Api]{ID: "m", Provider: "mistral", BaseURL: srv.URL, MaxTokens: 1000}
	stream := StreamSimpleMistral(model, src.ChatContext{}, &src.SimpleStreamOptions{StreamOptions: src.StreamOptions{
		APIKey:    "test",
		OnPayload: func(any) any { return map[string]any{"marker": 1} },
	}})
	for range stream() {
	}
	select {
	case got := <-bodies:
		if !strings.Contains(got, "marker") {
			t.Errorf("request body = %s", got)
		}
	default:
		t.Error("no request sent")
	}
}
