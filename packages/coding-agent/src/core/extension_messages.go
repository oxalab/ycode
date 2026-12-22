package ycode

// extension_messages.go carries messages across the extension boundary: the
// app's message types as JS sees them (pi's roles and camelCase keys), and what
// handlers return back into typed messages.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	sdk "ycode/packages/agent-sdk/src"
	"ycode/packages/coding-agent/src/core/extensions"
	"ycode/packages/llm/src"
)

func (m BashExecutionMessage) JSValue() any {
	out := map[string]any{
		"role": m.Role(), "command": m.Command, "output": m.Output,
		"cancelled": m.Cancelled, "truncated": m.Truncated, "timestamp": m.Timestamp,
	}
	if m.ExitCode != nil {
		out["exitCode"] = *m.ExitCode
	}
	if m.FullOutputPath != "" {
		out["fullOutputPath"] = m.FullOutputPath
	}
	if m.ExcludeFromContext {
		out["excludeFromContext"] = true
	}
	return out
}

func (m CustomMessage) JSValue() any {
	out := map[string]any{
		"role": m.Role(), "customType": m.CustomType, "content": m.Content,
		"display": m.Display, "timestamp": m.Timestamp,
	}
	if m.Details != nil {
		out["details"] = m.Details
	}
	return out
}

func (m BranchSummaryMessage) JSValue() any {
	return map[string]any{
		"role": m.Role(), "summary": m.Summary, "fromId": m.FromID, "timestamp": m.Timestamp,
	}
}

func (m CompactionSummaryMessage) JSValue() any {
	return map[string]any{
		"role": m.Role(), "summary": m.Summary, "tokensBefore": m.TokensBefore, "timestamp": m.Timestamp,
	}
}

// messageFromExtension converts a message a handler returned: a typed one from
// a Go handler as is, a JS object by its role.
func messageFromExtension(v any) (sdk.AgentMessage, error) {
	if m, ok := v.(sdk.AgentMessage); ok {
		return m, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	m, err := decodeMessage(raw, true)
	if err != nil {
		return nil, fmt.Errorf("invalid message: %w", err)
	}
	return m, nil
}

// messagesFromExtension converts a whole list, or none of it.
func messagesFromExtension(items []any) ([]sdk.AgentMessage, error) {
	out := make([]sdk.AgentMessage, len(items))
	for i, item := range items {
		m, err := messageFromExtension(item)
		if err != nil {
			return nil, fmt.Errorf("messages[%d]: %w", i, err)
		}
		out[i] = m
	}
	return out, nil
}

// customMessageFromExtension builds the message a before_agent_start handler
// asked to add: { customType, content, display, details }.
func customMessageFromExtension(v any) (sdk.AgentMessage, error) {
	if m, ok := v.(sdk.AgentMessage); ok {
		return m, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	m, err := decodeCustomMessage(raw, true)
	if err != nil {
		return nil, fmt.Errorf("invalid message: %w", err)
	}
	return CreateCustomMessage(m.CustomType, m.Content, m.Display, m.Details, currentTimeMillis()), nil
}

// contentFromExtension converts the content blocks a tool_result handler
// returned. Anything that is not a block still reaches the model, as text.
func contentFromExtension(items []any) []llm.ContentBlock {
	blocks := make([]llm.ContentBlock, 0, len(items))
	for _, item := range items {
		switch v := item.(type) {
		case llm.ContentBlock:
			blocks = append(blocks, v)
			continue
		case string:
			blocks = append(blocks, llm.TextContent{Type: "text", Text: v})
			continue
		}
		raw, err := json.Marshal(item)
		if err != nil {
			continue
		}
		if decoded, err := decodeContentBlocks([]json.RawMessage{raw}, true); err == nil {
			blocks = append(blocks, decoded...)
		} else {
			blocks = append(blocks, llm.TextContent{Type: "text", Text: string(raw)})
		}
	}
	return blocks
}

func reportExtensionError(runner *extensions.ExtensionRunner, event string, err error) {
	runner.EmitError(extensions.ExtensionError{Event: event, Error: err.Error()})
}

// replaceFinishedMessage is the agent's OnMessageEnd hook: it asks the
// message_end handlers for a replacement before the message is used anywhere.
// The handlers run on the event queue, so they see events in order, and the
// agent loop waits for them here. Aborting the run ends an async handler's wait.
func (s *AgentSession) replaceFinishedMessage(message sdk.AgentMessage, _ context.Context) sdk.AgentMessage {
	runner := s.extensionRunner
	if runner == nil || !runner.HasHandlers("message_end") {
		return message
	}
	done := make(chan sdk.AgentMessage, 1)
	queued := s.enqueueEvent(func() {
		out := message
		defer func() { done <- out }()
		runner.IgnoreStale(func() {
			replacement, _ := runner.EmitMessageEnd(context.Background(), &extensions.MessageEndEvent{
				Type:    "message_end",
				Message: message,
			})
			if replacement == nil {
				return
			}
			m, err := messageFromExtension(replacement)
			if err != nil {
				reportExtensionError(runner, "message_end", err)
				return
			}
			out = m
		})
	})
	if !queued {
		return message
	}
	return <-done
}

// enqueueEvent puts fn on the event queue. False when the session has been
// disposed, which closes the queue under a run that may still be finishing.
func (s *AgentSession) enqueueEvent(fn func()) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	s.agentEventQueue <- fn
	return true
}

// WaitForExtensionMessages blocks until the messages extensions sent with
// pi.sendUserMessage have been answered.
func (s *AgentSession) WaitForExtensionMessages() {
	if jr := s.extensionJSRuntime(); jr != nil {
		jr.WaitForSends()
	}
}

var errNoContent = errors.New("content must be a string or an array of blocks")
