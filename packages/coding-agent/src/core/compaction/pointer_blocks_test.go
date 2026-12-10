package compaction

// Regression for the E2 e2e finding: the openai-completions provider stores
// streamed assistant blocks as POINTERS (*TextContent / *ThinkingContent /
// *ToolCall — it mutates them in place across deltas, openai-completions.go),
// and every value-only type switch in this package silently missed them.
// Observed live: EstimateTokens returned 0 for real assistant turns (cut
// points degenerated), SerializeConversation dropped every [Assistant]: line,
// and extractTextFromContent returned "" — compaction produced empty summaries
// for healthy conversations. The in-process tests passed because they build
// VALUE blocks by hand; these tests use the provider's actual shapes.

import (
	"strings"
	"testing"

	llm "ycode/packages/llm/src"
)

// providerShapedAssistant mirrors the block shapes the provider actually
// stores (pointer TextContent + pointer ThinkingContent + pointer ToolCall).
func providerShapedAssistant(text, thinking, toolName string) llm.AssistantMessage {
	msg := llm.AssistantMessage{Role: llm.RoleAssistant}
	if thinking != "" {
		msg.Content = append(msg.Content, &llm.ThinkingContent{Type: "thinking", Thinking: thinking})
	}
	if text != "" {
		msg.Content = append(msg.Content, &llm.TextContent{Type: "text", Text: text})
	}
	if toolName != "" {
		msg.Content = append(msg.Content, &llm.ToolCall{
			ID:        "call_ptr_1",
			Name:      toolName,
			Arguments: map[string]any{"path": "/tmp/pointer.txt"},
		})
	}
	return msg
}

func TestEstimateTokensSeesPointerBlocks(t *testing.T) {
	msg := providerShapedAssistant("12345678", "thinking text here", "read")
	// 8 chars text → 2; 18 chars thinking → 5; toolcall name+args json → >0.
	if got := EstimateTokens(msg); got <= 2 {
		t.Fatalf("EstimateTokens(pointer blocks) = %d, want > 2", got)
	}
	// A pointer block on a tool result counts too (image ≈ 4800 chars).
	tr := llm.ToolResultMessage[any]{
		Role:    llm.RoleTool,
		Content: []llm.ContentBlock{&llm.ImageContent{Type: "image"}},
	}
	if got := EstimateTokens(tr); got < 1000 {
		t.Fatalf("EstimateTokens(pointer image) = %d, want >= 1000", got)
	}
}

func TestSerializeConversationSeesPointerBlocks(t *testing.T) {
	msgs := []llm.Message{
		llm.UserMessage{Role: llm.RoleUser, Content: []llm.ContentBlock{
			&llm.TextContent{Type: "text", Text: "pointer user text"},
		}},
		providerShapedAssistant("pointer answer", "pointer thinking", "read"),
		llm.ToolResultMessage[any]{Role: llm.RoleTool, Content: []llm.ContentBlock{
			&llm.TextContent{Type: "text", Text: "pointer result"},
		}},
	}
	out := SerializeConversation(msgs)
	for _, want := range []string{
		"[User]: pointer user text",
		"[Assistant thinking]: pointer thinking",
		"[Assistant]: pointer answer",
		`[Assistant tool calls]: read(path="/tmp/pointer.txt")`,
		"[Tool result]: pointer result",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("SerializeConversation missing %q in:\n%s", want, out)
		}
	}
}

func TestExtractTextFromContentSeesPointerBlocks(t *testing.T) {
	blocks := []llm.ContentBlock{
		&llm.TextContent{Type: "text", Text: "alpha"},
		llm.TextContent{Type: "text", Text: "beta"},
	}
	if got := extractTextFromContent(blocks); got != "alpha\nbeta" {
		t.Fatalf("extractTextFromContent = %q, want alpha\nbeta", got)
	}
}

func TestExtractFileOpsSeesPointerToolCalls(t *testing.T) {
	ops := CreateFileOps()
	ExtractFileOpsFromMessage(providerShapedAssistant("", "", "edit"), ops)
	if !ops.Edited["/tmp/pointer.txt"] {
		t.Fatalf("pointer ToolCall not seen by ExtractFileOpsFromMessage: %+v", ops)
	}
}
