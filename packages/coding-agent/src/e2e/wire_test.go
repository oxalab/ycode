package e2e

// The scripted LLM server: a local HTTP endpoint speaking the exact SSE wire
// the openai-completions provider speaks (hand-verified against
// packages/llm/src/providers fixtures — request params {model, messages,
// stream:true, tools:[{type:"function",function:{...}}]}; response
// `data: {chunk}\n\n` lines with choices[].delta and finish_reason, terminated
// by `data: [DONE]`; finish_reason "tool_calls" maps to a tool-call stop).
// models.json's custom provider points at this server, so the REAL binary
// runs full agent turns offline.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// chunkGen produces the SSE payloads for one request; it receives the decoded
// request body so a scripted "model" can echo tool results back.
type chunkGen func(body map[string]any) []string

type llmServer struct {
	srv *httptest.Server

	mu     sync.Mutex
	got    []map[string]any
	script []chunkGen
	// failFrom makes every request at index >= failFrom fail with HTTP 500
	// (compaction error-path tests). Index-based alone would only kill the
	// first attempt — the provider's retry would land on the next script slot
	// (or the benign script-exhausted default) and succeed. Negative = off.
	failFrom int
}

// newLLMServer starts the scripted provider endpoint. The models.json baseUrl
// must be srv.URL + chatCompletionsPath (the provider POSTs to the configured
// URL verbatim).
func newLLMServer(t *testing.T, script ...chunkGen) *llmServer {
	t.Helper()
	s := &llmServer{script: script, failFrom: -1}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *llmServer) url() string { return s.srv.URL + "/chat/completions" }

// bodies returns a copy of every request body received so far.
func (s *llmServer) bodies() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]map[string]any, len(s.got))
	copy(out, s.got)
	return out
}

func (s *llmServer) handle(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		body = map[string]any{"_undecodable": string(raw)}
	}

	s.mu.Lock()
	idx := len(s.got)
	s.got = append(s.got, body)
	fail := s.failFrom >= 0 && idx >= s.failFrom
	var gen chunkGen
	if !fail && idx < len(s.script) {
		gen = s.script[idx]
	}
	s.mu.Unlock()

	// The script runs OUTSIDE s.mu — a script that calls t.Fatalf Goexits its
	// goroutine, and Goexit has no chance to release a lock held across the
	// call (that deadlocked the whole server once already).
	var chunks []string
	if gen != nil {
		chunks = gen(body)
	}

	if fail {
		http.Error(w, "e2e scripted failure", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	if idx >= len(s.script) || chunks == nil {
		// Script exhausted — end the turn cleanly so the child never hangs.
		chunks = []string{`{"id":"e2e","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`}
	}
	for _, c := range chunks {
		fmt.Fprintf(w, "data: %s\n\n", c)
		if fl != nil {
			fl.Flush()
		}
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	if fl != nil {
		fl.Flush()
	}
}

// ============================================================================
// Chunk builders (shapes mirrored from the provider test fixtures)
// ============================================================================

func textChunks(text string) []string {
	return []string{
		fmt.Sprintf(`{"id":"e2e","choices":[{"index":0,"delta":{"content":%q},"finish_reason":null}]}`, text),
		`{"id":"e2e","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	}
}

func toolCallChunks(id, name, argsJSON string) []string {
	return []string{
		fmt.Sprintf(`{"id":"e2e","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":%q,`+
			`"function":{"name":%q,"arguments":%q}}]},"finish_reason":null}]}`, id, name, argsJSON),
		`{"id":"e2e","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	}
}

// usageChunks is textChunks whose final chunk also carries top-level usage —
// the provider parses it (openai-completions.go:928-950) into the assistant
// message, and compaction's ShouldCompact reads TotalTokens =
// (prompt−cache)+completion. This is the deterministic auto-compaction trigger.
func usageChunks(text string, promptTokens, completionTokens int) []string {
	return []string{
		fmt.Sprintf(`{"id":"e2e","choices":[{"index":0,"delta":{"content":%q},"finish_reason":null}]}`, text),
		fmt.Sprintf(`{"id":"e2e","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],`+
			`"usage":{"prompt_tokens":%d,"completion_tokens":%d}}`, promptTokens, completionTokens),
	}
}

// ============================================================================
// Request-side assertions
// ============================================================================

// toolsJSON extracts the request's tools array (nil if absent).
func toolsJSON(body map[string]any) []any {
	arr, _ := body["tools"].([]any)
	return arr
}

// toolNames returns every function name in a request's tools array.
func toolNames(body map[string]any) []string {
	var out []string
	for _, t := range toolsJSON(body) {
		m, _ := t.(map[string]any)
		fn, _ := m["function"].(map[string]any)
		if n, _ := fn["name"].(string); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// toolResultMessages returns the role:"tool" messages of a request.
func toolResultMessages(body map[string]any) []map[string]any {
	msgs, _ := body["messages"].([]any)
	var out []map[string]any
	for _, m := range msgs {
		if mm, ok := m.(map[string]any); ok && mm["role"] == "tool" {
			out = append(out, mm)
		}
	}
	return out
}

// toolCallMessageIDs returns every assistant tool_calls id in a request
// (what the tool result's tool_call_id must pair with).
func toolCallMessageIDs(body map[string]any) []string {
	msgs, _ := body["messages"].([]any)
	var out []string
	for _, m := range msgs {
		mm, ok := m.(map[string]any)
		if !ok || mm["role"] != "assistant" {
			continue
		}
		content, _ := mm["content"].([]any)
		for _, c := range content {
			cm, _ := c.(map[string]any)
			if ct, _ := cm["type"].(string); ct == "toolCall" {
				if id, _ := cm["id"].(string); id != "" {
					out = append(out, id)
				}
			}
		}
	}
	return out
}

// lastTextOf returns the trailing text of an llm message's content array.
func lastTextOf(msg map[string]any) string {
	content, _ := msg["content"].([]any)
	var sb strings.Builder
	for _, c := range content {
		cm, _ := c.(map[string]any)
		if t, _ := cm["type"].(string); t == "text" {
			s, _ := cm["text"].(string)
			sb.WriteString(s)
		}
	}
	return sb.String()
}

// messageDump renders a request's messages array readably (probe aid).
func messageDump(body map[string]any) string {
	msgs, _ := body["messages"].([]any)
	var out []string
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		out = append(out, fmt.Sprintf("role=%v toolCallId=%v content=%#v", mm["role"], mm["tool_call_id"], mm["content"]))
	}
	return strings.Join(out, " | ")
}
