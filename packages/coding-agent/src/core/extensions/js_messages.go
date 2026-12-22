package extensions

// js_messages.go: how the app's own message types look to JS handlers.
//
// The llm messages carry json tags and a role. The app's (custom messages, bash
// runs, summaries) do not: they are stored on disk with Go field names and no
// role. Changing that would change the session format, so they are translated
// only here, on the way into a JS handler. Go handlers get the typed values.

import (
	llm "ycode/packages/llm/src"
)

// JSValuer is implemented by messages that look different to JS than their Go
// JSON form does.
type JSValuer interface{ JSValue() any }

func jsMessage(m any) any {
	if v, ok := m.(JSValuer); ok {
		return v.JSValue()
	}
	return m
}

func jsMessages[M any](msgs []M) []any {
	out := make([]any, len(msgs))
	for i, m := range msgs {
		out[i] = jsMessage(m)
	}
	return out
}

// jsEvent returns event with its messages in the form JS handlers see. The
// caller's event is left alone.
func jsEvent(event any) any {
	switch e := event.(type) {
	case *ContextEvent:
		c := *e
		c.Messages = jsMessages(e.Messages)
		return &c
	case *MessageEndEvent:
		c := *e
		c.Message = jsMessage(e.Message)
		return &c
	case map[string]any:
		out := make(map[string]any, len(e))
		for k, v := range e {
			out[k] = v
		}
		if m, ok := out["message"]; ok {
			out["message"] = jsMessage(m)
		}
		if msgs, ok := out["messages"].([]llm.Message); ok {
			out["messages"] = jsMessages(msgs)
		}
		return out
	}
	return event
}
