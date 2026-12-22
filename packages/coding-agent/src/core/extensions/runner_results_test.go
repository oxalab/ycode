package extensions

// runner_results_test.go — what each event does with the value a handler
// returns, for JS handlers (the real runtime) and for Go ones.

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func wantJSON(t *testing.T, what string, got any, want string) {
	t.Helper()
	var g, w any
	_ = json.Unmarshal([]byte(asJSON(t, got)), &g)
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("%s = %s, want %s", what, asJSON(t, got), want)
	}
}

// Two extensions, so every chain is exercised: the second one's result shows
// what it was given.
func TestHandlerResultsFromJS(t *testing.T) {
	h := newJSHost(t, sleepFn+`export default (pi: any) => {
		pi.on("before_agent_start", async (e: any) => { await sleep(1); return {
			systemPrompt: e.systemPrompt + " A", message: { customType: "note", content: "for " + e.prompt, display: true } }; });
		pi.on("context", async (e: any) => ({ messages: e.messages.slice(1) }));
		pi.on("input", async (e: any) => {
			if (e.text === "stop") return { action: "handled" };
			if (e.text === "same") return { action: "continue" };
			return { action: "transform", text: e.text + " via " + e.source }; });
		pi.on("resources_discover", async (e: any) => ({ skillPaths: ["s1"], themePaths: [e.reason] }));
		pi.on("user_bash", async (e: any) => ({ result: { output: "ran " + e.command, exitCode: 0 } }));
		pi.on("before_provider_request", async (e: any) => ({ ...e.payload, a: 1 }));
		pi.on("tool_result", async (e: any) => ({ content: [{ type: "text", text: e.content[0].text + "!" + e.input.x }] }));
		pi.on("message_end", async (e: any) => ({ message: { ...e.message, content: e.message.content + " one" } }));
	};`, `export default (pi: any) => {
		pi.on("before_agent_start", (e: any) => ({ systemPrompt: e.systemPrompt + " B", message: { customType: "two", content: "x", display: false } }));
		pi.on("context", (e: any) => ({ messages: [...e.messages, { role: "user", content: "added" }] }));
		pi.on("input", (e: any) => ({ action: "transform", text: "[" + e.text + "]" }));
		pi.on("resources_discover", () => ({ skillPaths: ["s2"], promptPaths: ["p"] }));
		pi.on("user_bash", () => ({ result: { output: "second" } }));
		pi.on("before_provider_request", (e: any) => ({ ...e.payload, b: e.payload.a + 1 }));
		pi.on("tool_result", (e: any) => ({ details: { saw: e.content[0].text, was: e.details }, isError: !e.isError }));
		pi.on("message_end", (e: any) => ({ message: { ...e.message, content: e.message.content + " two" } }));
	};`)
	ctx := context.Background()

	start, err := h.EmitBeforeAgentStart(ctx, "hi", nil, "base", nil)
	if err != nil || start == nil || start.SystemPrompt == nil || *start.SystemPrompt != "base A B" {
		t.Fatalf("before_agent_start = %+v %v", start, err)
	}
	wantJSON(t, "messages", start.Messages, `[{"customType":"note","content":"for hi","display":true},{"customType":"two","content":"x","display":false}]`)

	msgs, _ := h.EmitContext(ctx, []any{map[string]any{"role": "user", "content": "1"}, map[string]any{"role": "user", "content": "2"}})
	wantJSON(t, "context", msgs, `[{"role":"user","content":"2"},{"role":"user","content":"added"}]`)

	image := map[string]any{"type": "image", "data": "AA"}
	in := h.EmitInput(ctx, "go", []any{image}, InputSourceRPC)
	wantJSON(t, "input", in, `{"action":"transform","text":"[go via rpc]","images":[{"type":"image","data":"AA"}]}`)
	if in := h.EmitInput(ctx, "stop", nil, InputSourceRPC); in.Action != "handled" {
		t.Errorf("input stop = %+v", in)
	}
	if in := h.EmitInput(ctx, "same", nil, InputSourceRPC); in.Text != "[same]" {
		t.Errorf("input same = %+v", in)
	}

	res := h.EmitResourcesDiscover(ctx, "/w", "startup")
	var skills []string
	for _, p := range res.SkillPaths {
		skills = append(skills, p.Path)
	}
	if strings.Join(skills, ",") != "s1,s2" || len(res.PromptPaths) != 1 || len(res.ThemePaths) != 1 || res.ThemePaths[0].Path != "startup" {
		t.Errorf("resources = %+v", res)
	}

	bash, _ := h.EmitUserBash(ctx, &UserBashEvent{Type: "user_bash", Command: "ls"})
	wantJSON(t, "user_bash", bash, `{"result":{"output":"ran ls","exitCode":0}}`)

	payload, _ := h.EmitBeforeProviderRequest(ctx, map[string]any{"model": "m"})
	wantJSON(t, "payload", payload, `{"model":"m","a":1,"b":2}`)

	tr, _ := h.EmitToolResult(ctx, &ToolResultEvent{Type: "tool_result", Args: map[string]any{"x": 5},
		Content: []any{map[string]any{"type": "text", "text": "out"}}, Result: "d"})
	wantJSON(t, "tool_result", tr, `{"content":[{"type":"text","text":"out!5"}],"details":{"saw":"out!5","was":"d"},"isError":true}`)

	end, _ := h.EmitMessageEnd(ctx, &MessageEndEvent{Type: "message_end", Message: map[string]any{"role": "user", "content": "m"}})
	wantJSON(t, "message_end", end, `{"role":"user","content":"m one two"}`)

	if errs := h.reported(); len(errs) != 0 {
		t.Errorf("reported errors: %+v", errs)
	}
}

func TestHandlerResultsEdgeCases(t *testing.T) {
	h := newJSHost(t, `export default (pi: any) => {
		pi.on("message_end", (e: any) => e.message.role === "user" ? { message: { role: "assistant", content: [] } } : undefined);
		pi.on("tool_result", (e: any) => e.toolName === "clear" ? { isError: false } : undefined);
		pi.on("before_agent_start", (e: any) => e.prompt === "msg" ? { message: { customType: "c", content: "x" } } : undefined);
		pi.on("context", (e: any) => e.messages.length === 2 ? { messages: [] } : e.messages.length === 3 ? { messages: "nope" } : true);
		pi.on("input", () => "ignored");
	};`)
	ctx := context.Background()
	if got, _ := h.EmitMessageEnd(ctx, &MessageEndEvent{Message: map[string]any{"role": "user"}}); got != nil {
		t.Errorf("a replacement with another role was accepted: %v", got)
	}
	h.waitError(t, "message_end handlers must return a message with the same role")

	r, _ := h.EmitToolResult(ctx, &ToolResultEvent{ToolName: "clear", IsError: true, Result: "d"})
	if r == nil || r.IsError == nil || *r.IsError || r.Content != nil || r.Details != nil {
		t.Errorf("clearing isError = %+v, want only isError=false", r)
	}
	if r, _ := h.EmitToolResult(ctx, &ToolResultEvent{ToolName: "other"}); r != nil {
		t.Errorf("untouched result = %+v, want nil", r)
	}
	s, _ := h.EmitBeforeAgentStart(ctx, "msg", nil, "base", nil)
	if s == nil || len(s.Messages) != 1 || s.SystemPrompt != nil {
		t.Errorf("message only = %+v, want no system prompt change", s)
	}
	one := []any{map[string]any{"role": "user"}}
	if m, _ := h.EmitContext(ctx, one); len(m) != 1 {
		t.Errorf("context returning true = %v, want unchanged", m)
	}
	if m, _ := h.EmitContext(ctx, append(one, one...)); m == nil || len(m) != 0 {
		t.Errorf("context returning [] = %v, want emptied", m)
	}
	if m, _ := h.EmitContext(ctx, append(append(one, one...), one...)); len(m) != 3 {
		t.Errorf("context returning a string = %v, want unchanged", m)
	}
	image := []any{map[string]any{"type": "image", "data": "AA"}} // a map: == on it panics
	if in := h.EmitInput(ctx, "x", image, InputSourceRPC); in.Action != "continue" {
		t.Errorf("input returning a string = %+v", in)
	}
}

// Go handlers return the typed structs; those keep working.
func TestHandlerResultsFromGo(t *testing.T) {
	prompt := "new"
	returns := map[string]any{
		"before_agent_start": &BeforeAgentStartEventResult{SystemPrompt: &prompt},
		"context":            &ContextEventResult{Messages: []any{"m"}},
		"input":              &InputEventResult{Action: "transform", Text: "t"},
		"resources_discover": &ResourcesDiscoverResult{SkillPaths: []string{"s"}},
		"user_bash":          &UserBashEventResult{Result: "r"},
		"tool_call":          &ToolCallEventResult{Block: true, Reason: "why"},
		"tool_result":        &ToolResultEventResult{Details: "d"},
		"message_end":        MessageEndEventResult{Message: map[string]any{"role": "user", "n": 1}},
	}
	ext := NewExtension("go", "go", nil)
	for name, ret := range returns {
		ext.Handlers[name] = append(ext.Handlers[name], func(any, any) (any, error) { return ret, nil })
	}
	r := NewExtensionRunner([]*Extension{ext}, CreateExtensionRuntime(), "/w", nil, nil)
	ctx := context.Background()
	if s, _ := r.EmitBeforeAgentStart(ctx, "", nil, "old", nil); s == nil || *s.SystemPrompt != "new" {
		t.Errorf("before_agent_start = %+v", s)
	}
	if m, _ := r.EmitContext(ctx, nil); len(m) != 1 || m[0] != "m" {
		t.Errorf("context = %v", m)
	}
	if in := r.EmitInput(ctx, "x", nil, InputSourceRPC); in.Text != "t" {
		t.Errorf("input = %+v", in)
	}
	if p := r.EmitResourcesDiscover(ctx, "", ""); len(p.SkillPaths) != 1 {
		t.Errorf("resources = %+v", p)
	}
	if b, _ := r.EmitUserBash(ctx, &UserBashEvent{}); b == nil || b.Result != "r" {
		t.Errorf("user_bash = %+v", b)
	}
	if c, _ := r.EmitToolCall(ctx, &ToolCallEvent{}); c == nil || !c.Block || c.Reason != "why" {
		t.Errorf("tool_call = %+v", c)
	}
	if tr, _ := r.EmitToolResult(ctx, &ToolResultEvent{}); tr == nil || tr.Details != "d" {
		t.Errorf("tool_result = %+v", tr)
	}
	if m, _ := r.EmitMessageEnd(ctx, &MessageEndEvent{Message: map[string]any{"role": "user"}}); m == nil {
		t.Error("message_end replacement lost")
	}
}
