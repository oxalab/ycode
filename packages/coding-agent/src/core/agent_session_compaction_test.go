package ycode

// agent_session_compaction_test.go pins completeSimple's option pass-through
// (audit #32): the caller's maxTokens budget must reach the provider options —
// it used to be dropped on the floor, letting provider defaults
// (min(model.maxTokens, 32000) / model.maxTokens/3) win.

import (
	"context"
	"testing"

	llm "ycode/packages/llm/src"
)

func TestCompleteSimple_PassesMaxTokens(t *testing.T) {
	api := llm.Api("test-complete-simple-capture")
	var captured *int
	llm.RegisterApiProvider(llm.ApiProvider{
		Api: api,
		StreamSimple: func(ctx context.Context, model llm.Model[llm.Api], chatCtx llm.ChatContext, options *llm.SimpleStreamOptions) <-chan llm.AssistantMessageEvent {
			if options != nil {
				captured = options.MaxTokens
			}
			ch := make(chan llm.AssistantMessageEvent, 1)
			ch <- llm.AssistantMessageEvent{Type: "done", Message: &llm.AssistantMessage{Role: llm.RoleAssistant}}
			close(ch)
			return ch
		},
	}, "test")

	sm := NewSettingsManager(NewFileSettingsStorage(t.TempDir(), t.TempDir()))
	s := &AgentSession{SettingsManager: sm}
	model := &llm.Model[llm.Api]{ID: "test-model", Api: api}

	// Caller budget reaches the provider options.
	if _, err := s.completeSimple(context.Background(), model, "", nil, "", nil, 4096, llm.ThinkingLevel("")); err != nil {
		t.Fatalf("completeSimple: %v", err)
	}
	if captured == nil || *captured != 4096 {
		t.Errorf("captured MaxTokens = %v, want 4096", captured)
	}

	// Zero budget → nil (provider defaults preserved; matches TS's falsy
	// `options?.maxTokens || default` in the Anthropic path).
	captured = nil
	if _, err := s.completeSimple(context.Background(), model, "", nil, "", nil, 0, llm.ThinkingLevel("")); err != nil {
		t.Fatalf("completeSimple: %v", err)
	}
	if captured != nil {
		t.Errorf("captured MaxTokens = %d, want nil (zero budget → provider defaults)", *captured)
	}
}

// ============================================================================
// F-C: the JS-bridged session_before_compact override. ExtensionRunner.Emit
// hands the caller a plain map (jsValueToGo), so the historical type assert
// `m["compaction"].(*compaction.CompactionResult)` could NEVER match and the
// override was silently ignored. compactionResultFromBridge converts the map;
// the full flow (extension map → EXT_SUMMARY on the wire) is pinned by the
// e2e TestRPCExtensionCompactionOverride.
// ============================================================================

func TestCompactionResultFromBridge_FullPayload(t *testing.T) {
	res := compactionResultFromBridge(map[string]any{
		"summary":          "EXT_SUMMARY",
		"firstKeptEntryId": "entry-42",
		"tokensBefore":     float64(1234),
		"details": map[string]any{
			"readFiles":     []any{"a.go", "b.ts"},
			"modifiedFiles": []any{"c.go"},
		},
	})
	if res == nil {
		t.Fatalf("full payload converted to nil")
	}
	if res.Summary != "EXT_SUMMARY" {
		t.Fatalf("Summary = %q, want EXT_SUMMARY", res.Summary)
	}
	if res.FirstKeptEntry == nil || res.FirstKeptEntry.ID != "entry-42" {
		t.Fatalf("FirstKeptEntry = %+v, want ID entry-42", res.FirstKeptEntry)
	}
	if res.TokensBefore != 1234 {
		t.Fatalf("TokensBefore = %d, want 1234", res.TokensBefore)
	}
	if len(res.ReadFiles) != 2 || res.ReadFiles[1] != "b.ts" {
		t.Fatalf("ReadFiles = %v, want [a.go b.ts]", res.ReadFiles)
	}
	if len(res.ModifiedFiles) != 1 || res.ModifiedFiles[0] != "c.go" {
		t.Fatalf("ModifiedFiles = %v, want [c.go]", res.ModifiedFiles)
	}
}

func TestCompactionResultFromBridge_MinimalAndInvalid(t *testing.T) {
	// Minimal: summary only.
	res := compactionResultFromBridge(map[string]any{"summary": "S"})
	if res == nil || res.Summary != "S" || res.FirstKeptEntry != nil || res.TokensBefore != 0 {
		t.Fatalf("minimal payload → %+v, want summary-only", res)
	}
	// A summary-less payload is NOT an override (the caller must fall through
	// to the LLM summarize call).
	if res := compactionResultFromBridge(map[string]any{"tokensBefore": float64(5)}); res != nil {
		t.Fatalf("summary-less payload → %+v, want nil", res)
	}
	if res := compactionResultFromBridge("not a map"); res != nil {
		t.Fatalf("non-map payload → %+v, want nil", res)
	}
	if res := compactionResultFromBridge(nil); res != nil {
		t.Fatalf("nil payload → %+v, want nil", res)
	}
}
