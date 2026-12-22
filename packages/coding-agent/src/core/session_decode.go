package ycode

// session_decode.go decodes persisted session entries into typed messages.
//
// SessionEntry.Message is the llm.Message interface, and encoding/json cannot
// populate a non-empty interface — before this file existed, every persisted
// message entry failed json.Unmarshal and was silently dropped by GetEntries
// and buildIndex, so /resume (and --continue) produced an empty transcript AND
// a lost LLM context (docs/session-resume-bug.md).
//
// This helper is the single decode path for both readers. It lives in package
// ycode (core) because BashExecutionMessage/CustomMessage/etc. are defined
// here and compaction cannot import its parent (core → compaction → llm).

import (
	"encoding/json"
	"fmt"

	"ycode/packages/coding-agent/src/core/compaction"
	llm "ycode/packages/llm/src"
)

// decodeSessionEntry decodes one raw JSONL line into a SessionEntry with a
// typed Message. Non-message entries behave exactly like a plain
// json.Unmarshal (they never touch the interface field). Message entries
// always fail the plain unmarshal (the interface field), so their Message is
// decoded manually, keyed on role (or key-shape for the tagless core message
// structs).
func decodeSessionEntry(raw json.RawMessage) (*compaction.SessionEntry, error) {
	entry := &compaction.SessionEntry{}
	if err := json.Unmarshal(raw, entry); err == nil {
		return entry, nil
	}
	// The plain unmarshal failed. encoding/json still populates every other
	// field before returning the UnmarshalTypeError for the interface Message
	// field — only EntryTypeMessage entries are expected to fail; anything
	// else is genuinely malformed.
	var probe struct {
		Type    string          `json:"type"`
		Message json.RawMessage `json:"message"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, err
	}
	if probe.Type != string(compaction.EntryTypeMessage) || len(probe.Message) == 0 {
		return nil, fmt.Errorf("session entry: cannot decode type %q", probe.Type)
	}
	msg, err := decodeMessage(probe.Message, false)
	if err != nil {
		return nil, err
	}
	entry.Message = msg
	return entry, nil
}

// decodeMessage decodes a message object into its concrete llm.Message (or core
// message) type. strict is for messages that come from an extension: content we
// cannot represent is then an error the author sees, instead of being skipped.
func decodeMessage(raw json.RawMessage, strict bool) (llm.Message, error) {
	var probe struct {
		Role string `json:"role"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, err
	}

	switch probe.Role {
	// Tagged llm message shapes (role is serialized on disk).
	case string(llm.RoleUser):
		var shadow struct {
			llm.UserMessage
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(raw, &shadow); err != nil {
			return nil, err
		}
		blocks, err := decodeContent(shadow.Content, strict)
		if err != nil {
			return nil, err
		}
		shadow.UserMessage.Content = blocks
		return shadow.UserMessage, nil
	case string(llm.RoleAssistant):
		var shadow struct {
			llm.AssistantMessage
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(raw, &shadow); err != nil {
			return nil, err
		}
		blocks, err := decodeContent(shadow.Content, strict)
		if err != nil {
			return nil, err
		}
		shadow.AssistantMessage.Content = blocks
		return shadow.AssistantMessage, nil
	case string(llm.RoleTool), "toolResult": // pi's name for the role
		var shadow struct {
			llm.ToolResultMessage[any]
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(raw, &shadow); err != nil {
			return nil, err
		}
		blocks, err := decodeContent(shadow.Content, strict)
		if err != nil {
			return nil, err
		}
		shadow.ToolResultMessage.Role = llm.RoleTool
		shadow.ToolResultMessage.Content = blocks
		return shadow.ToolResultMessage, nil

	// The core messages as extensions see them (JSValue). encoding/json matches
	// keys regardless of case, so the camelCase keys fill the untagged fields.
	case BashExecutionMessage{}.Role():
		return decodeAs[BashExecutionMessage](raw)
	case CustomMessage{}.Role():
		return decodeCustomMessage(raw, strict)
	case BranchSummaryMessage{}.Role():
		return decodeAs[BranchSummaryMessage](raw)
	case CompactionSummaryMessage{}.Role():
		return decodeAs[CompactionSummaryMessage](raw)
	}

	// Roleless legacy shapes: the core message structs (BashExecutionMessage
	// etc.) marshal with Go field names and no role key (Role() is a method,
	// not a serialized field). Sniff by their distinguishing keys.
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return nil, err
	}
	switch {
	case hasKey(keys, "Command"):
		return decodeAs[BashExecutionMessage](raw)
	case hasKey(keys, "CustomType"):
		return decodeCustomMessage(raw, strict)
	case hasKey(keys, "FromID"):
		return decodeAs[BranchSummaryMessage](raw)
	case hasKey(keys, "TokensBefore"):
		return decodeAs[CompactionSummaryMessage](raw)
	}
	return nil, fmt.Errorf("session message: unknown shape (role=%q)", probe.Role)
}

func decodeAs[M llm.Message](raw json.RawMessage) (llm.Message, error) {
	var m M
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// decodeCustomMessage decodes a CustomMessage and gives block content its real
// type: left as []any, ConvertToLlm would send the model an empty message.
func decodeCustomMessage(raw json.RawMessage, strict bool) (CustomMessage, error) {
	var m CustomMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, err
	}
	switch content := m.Content.(type) {
	case string:
	case []any:
		b, err := json.Marshal(content)
		if err != nil {
			return m, err
		}
		blocks, err := decodeContent(b, strict)
		if err == nil {
			m.Content = blocks
		} else if strict {
			return m, err
		}
	default:
		if strict {
			return m, errNoContent
		}
	}
	return m, nil
}

// decodeContent decodes message content: an array of blocks, or a string (pi's
// shorthand for one text block).
func decodeContent(raw json.RawMessage, strict bool) ([]llm.ContentBlock, error) {
	var text *string
	if json.Unmarshal(raw, &text) == nil && text != nil {
		return []llm.ContentBlock{llm.TextContent{Type: "text", Text: *text}}, nil
	}
	var items []json.RawMessage
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, errNoContent
		}
	}
	if items == nil && strict {
		return nil, errNoContent
	}
	return decodeContentBlocks(items, strict)
}

// decodeContentBlocks decodes a content array keyed on each block's "type"
// discriminator. Unknown block types are an error when strict; otherwise they
// are skipped (forward-compatible with content written by a newer binary)
// rather than failing the entry.
func decodeContentBlocks(raw []json.RawMessage, strict bool) ([]llm.ContentBlock, error) {
	blocks := make([]llm.ContentBlock, 0, len(raw))
	for _, r := range raw {
		var probe struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(r, &probe); err != nil {
			return nil, err
		}
		switch probe.Type {
		case "text":
			var b llm.TextContent
			if err := json.Unmarshal(r, &b); err != nil {
				return nil, err
			}
			blocks = append(blocks, b)
		case "thinking":
			var b llm.ThinkingContent
			if err := json.Unmarshal(r, &b); err != nil {
				return nil, err
			}
			blocks = append(blocks, b)
		case "toolCall":
			var b llm.ToolCall
			if err := json.Unmarshal(r, &b); err != nil {
				return nil, err
			}
			// Providers append *llm.ToolCall (see extractToolCalls) — match.
			blocks = append(blocks, &b)
		case "image":
			var b llm.ImageContent
			if err := json.Unmarshal(r, &b); err != nil {
				return nil, err
			}
			blocks = append(blocks, b)
		default:
			if strict {
				return nil, fmt.Errorf("unknown content block type %q", probe.Type)
			}
		}
	}
	return blocks, nil
}

func hasKey(keys map[string]json.RawMessage, key string) bool {
	_, ok := keys[key]
	return ok
}
