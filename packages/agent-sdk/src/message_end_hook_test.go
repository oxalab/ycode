package sdk

import (
	"context"
	"fmt"
	"strings"
	"testing"

	llm "ycode/packages/llm/src"
)

func messageText(m AgentMessage) string {
	var content []llm.ContentBlock
	switch v := m.(type) {
	case llm.UserMessage:
		content = v.Content
	case llm.AssistantMessage:
		content = v.Content
	case llm.ToolResultMessage[any]:
		content = v.Content
	}
	var b strings.Builder
	for _, c := range content {
		switch v := c.(type) {
		case llm.TextContent:
			b.WriteString(v.Text)
		case *llm.TextContent:
			b.WriteString(v.Text)
		}
	}
	return b.String()
}

func texts(msgs []AgentMessage) string {
	var out []string
	for _, m := range msgs {
		if s := messageText(m); s != "" {
			out = append(out, s)
		}
	}
	return strings.Join(out, " | ")
}

// The message OnMessageEnd returns must take the original's place everywhere:
// in the event, in later requests and in the run's result.
func TestOnMessageEndReplacesEverywhere(t *testing.T) {
	for _, mode := range []ToolExecutionMode{ToolExecutionSequential, ToolExecutionParallel} {
		t.Run(string(mode), func(t *testing.T) {
			text := func(s string) []llm.ContentBlock { return []llm.ContentBlock{llm.TextContent{Type: "text", Text: s}} }
			var requests []string
			streamFn := StreamFn(func(ctx context.Context, model llm.Model[llm.Api], chat llm.ChatContext, _ *llm.SimpleStreamOptions) <-chan llm.AssistantMessageEvent {
				requests = append(requests, texts(chat.Messages))
				msg := &llm.AssistantMessage{Role: llm.RoleAssistant, StopReason: llm.StopReasonStop, Content: text(fmt.Sprintf("answer%d", len(requests)))}
				if len(requests) == 1 {
					msg.StopReason = llm.StopReasonToolUse
					msg.Content = append(msg.Content, &llm.ToolCall{Type: "function", ID: "c1", Name: "echo", Arguments: map[string]any{}})
				}
				ch := make(chan llm.AssistantMessageEvent, 2)
				if len(requests) == 1 { // the other replies cover a stream without partials
					ch <- llm.AssistantMessageEvent{Type: "start", Partial: msg}
				}
				ch <- llm.AssistantMessageEvent{Type: "done", Message: msg}
				close(ch)
				return ch
			})
			tool := AgentTool[any]{Name: "echo", Execute: func(string, any, context.Context, AgentToolUpdateCallback[any]) (AgentToolResult[any], error) {
				return AgentToolResult[any]{Content: text("tool")}, nil
			}}
			steered := false
			config := AgentLoopConfig{
				ToolExecution: mode,
				ConvertToLlm:  func(msgs []AgentMessage) ([]llm.Message, error) { return append([]llm.Message{}, msgs...), nil },
				GetSteeringMessages: func() ([]AgentMessage, error) {
					if steered || len(requests) == 0 {
						return nil, nil
					}
					steered = true
					return []AgentMessage{llm.UserMessage{Role: llm.RoleUser, Content: text("steer")}}, nil
				},
				OnMessageEnd: func(m AgentMessage, _ context.Context) AgentMessage {
					switch v := m.(type) {
					case llm.UserMessage:
						v.Content = text(messageText(m) + "!")
						return v
					case llm.AssistantMessage:
						if len(requests) == 2 {
							return llm.UserMessage{} // another type: refused
						}
						v.Content = append(text(messageText(m)+"!"), v.Content[1:]...)
						return v
					case llm.ToolResultMessage[any]:
						v.Content = text(messageText(m) + "!")
						return v
					}
					return nil
				},
			}
			var events []AgentMessage
			result, err := RunAgentLoop([]AgentMessage{llm.UserMessage{Role: llm.RoleUser, Content: text("hi")}},
				AgentContext{Tools: []AgentTool[any]{tool}}, config, func(e AgentEvent) error {
					if end, ok := e.(EventMessageEnd); ok {
						events = append(events, end.Message)
					}
					return nil
				}, context.Background(), streamFn)
			if err != nil {
				t.Fatal(err)
			}
			if want := "hi!"; requests[0] != want {
				t.Errorf("request 1 = %q, want %q", requests[0], want)
			}
			if want := "hi! | answer1! | tool! | steer!"; len(requests) != 2 || requests[1] != want {
				t.Errorf("requests = %q, want the second to be %q", requests, want)
			}
			// The loop does not list steering messages in its result.
			want := "hi! | answer1! | tool! | answer2"
			if got := texts(result); got != want {
				t.Errorf("result = %q, want %q", got, want)
			}
			want = "hi! | answer1! | tool! | steer! | answer2"
			if got := texts(events); got != want {
				t.Errorf("events = %q, want %q", got, want)
			}
		})
	}
}
