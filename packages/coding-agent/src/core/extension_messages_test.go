package ycode

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "ycode/packages/agent-sdk/src"
	"ycode/packages/coding-agent/src/core/compaction"
	"ycode/packages/coding-agent/src/core/extensions"
	"ycode/packages/llm/src"
)

func textBlocks(s string) []llm.ContentBlock {
	return []llm.ContentBlock{llm.TextContent{Type: "text", Text: s}}
}

// newExtSession is a session with the given extension, a scripted model and the
// production event wiring. Each request's messages, as the model would get
// them, are recorded.
type extSession struct {
	*AgentSession
	mu       sync.Mutex
	requests []string
	errors   []string
}

func newExtSession(t *testing.T, source string, reply func(ctx context.Context, n int) llm.AssistantMessage) *extSession {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ext.ts")
	if err := os.WriteFile(path, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded := extensions.LoadExtensions([]string{path}, dir, nil)
	if len(loaded.Errors) > 0 {
		t.Fatalf("load: %+v", loaded.Errors)
	}
	t.Cleanup(loaded.JSRuntime.(*extensions.JSRuntime).Close)

	noCompaction := false
	x := &extSession{}
	agent := sdk.NewAgent(sdk.AgentOptions{
		ConvertToLlm: func(msgs []sdk.AgentMessage) ([]llm.Message, error) {
			anyMsgs := make([]any, len(msgs))
			for i, m := range msgs {
				anyMsgs[i] = m
			}
			return ConvertToLlm(anyMsgs), nil
		},
		StreamFn: func(ctx context.Context, _ llm.Model[llm.Api], chat llm.ChatContext, _ *llm.SimpleStreamOptions) <-chan llm.AssistantMessageEvent {
			b, _ := json.Marshal(chat.Messages)
			x.mu.Lock()
			x.requests = append(x.requests, string(b))
			n := len(x.requests)
			x.mu.Unlock()
			ch := make(chan llm.AssistantMessageEvent, 1)
			go func() {
				defer close(ch)
				msg := reply(ctx, n)
				ch <- llm.AssistantMessageEvent{Type: "done", Message: &msg}
			}()
			return ch
		},
	})
	x.AgentSession = &AgentSession{
		Agent:           agent,
		SessionManager:  NewSessionManager(dir, filepath.Join(dir, "sessions")),
		SettingsManager: InMemorySettingsManager(Settings{Compaction: &CompactionSettings{Enabled: &noCompaction}}),
		agentEventQueue: make(chan func(), 256),
		extensionRunner: extensions.NewExtensionRunner(loaded.Extensions, loaded.Runtime, dir, nil, nil),
	}
	x.extensionRunner.BindCore(nil, &extensions.ExtensionContextActions{
		GetSignal: func() context.Context { return agent.Signal() },
	}, nil)
	x.extensionRunner.OnError(func(e extensions.ExtensionError) {
		x.mu.Lock()
		x.errors = append(x.errors, e.Event+": "+e.Error)
		x.mu.Unlock()
	})
	go x.processEventQueue()
	agent.Subscribe(x.handleAgentEvent)
	x.installAgentToolHooks()
	return x
}

func (x *extSession) prompt(t *testing.T, text string) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- x.Agent.Prompt(context.Background(), llm.UserMessage{Role: llm.RoleUser, Content: textBlocks(text)})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("prompt did not return")
	}
	x.flush()
}

func (x *extSession) flush() {
	drained := make(chan struct{})
	x.enqueueEvent(func() { close(drained) })
	<-drained
}

func (x *extSession) persisted() string {
	var out []string
	for _, e := range x.SessionManager.GetEntries() {
		if e.Type == compaction.EntryTypeMessage {
			b, _ := json.Marshal(e.Message)
			out = append(out, string(b))
		}
	}
	return strings.Join(out, "\n")
}

func okReply(_ context.Context, _ int) llm.AssistantMessage {
	return llm.AssistantMessage{Role: llm.RoleAssistant, StopReason: llm.StopReasonStop, Content: textBlocks("SECRET answer")}
}

func TestMessageEndReplacement(t *testing.T) {
	x := newExtSession(t, `export default (pi: any) => pi.on("message_end", async (event: any) => {
		await new Promise(r => setTimeout(r, 20));
		if (event.message.role !== "assistant") return;
		return { message: { ...event.message, content: [{ type: "text", text: event.message.content[0].text.replace("SECRET", "[hidden]") }] } };
	});`, okReply)
	x.prompt(t, "one")
	x.prompt(t, "two")

	state, _ := json.Marshal(x.Agent.Messages())
	for where, got := range map[string]string{"next request": x.requests[1], "session": x.persisted(), "agent state": string(state)} {
		if !strings.Contains(got, "[hidden] answer") || strings.Contains(got, "SECRET") {
			t.Errorf("%s = %s", where, got)
		}
	}
	if len(x.errors) > 0 {
		t.Errorf("errors: %v", x.errors)
	}
}

// A replacement that cannot be used is reported, and the message stays.
func TestMessageEndBadReplacement(t *testing.T) {
	x := newExtSession(t, `export default (pi: any) => pi.on("message_end", (event: any) => {
		if (event.message.role === "user") return { message: { role: "assistant", content: [] } };
		return { message: { role: "assistant", content: [{ type: "video" }] } };
	});`, okReply)
	x.prompt(t, "one")
	if got := x.persisted(); !strings.Contains(got, "one") || !strings.Contains(got, "SECRET answer") {
		t.Errorf("session = %s", got)
	}
	got := strings.Join(x.errors, "\n")
	for _, want := range []string{"same role", `unknown content block type "video"`} {
		if !strings.Contains(got, want) {
			t.Errorf("errors = %q, want %q", got, want)
		}
	}
}

// Aborting must free a run whose message_end handler never settles, and the
// handler still gets to replace the message an abort ends.
func TestMessageEndAbort(t *testing.T) {
	x := newExtSession(t, `export default (pi: any) => pi.on("message_end", async (event: any) => {
		if (event.message.role === "user") { await new Promise(() => {}); }
	});`, okReply)
	done := make(chan struct{})
	go func() {
		defer close(done)
		x.Agent.Prompt(context.Background(), llm.UserMessage{Role: llm.RoleUser, Content: textBlocks("stuck")})
	}()
	time.Sleep(100 * time.Millisecond)
	x.Agent.Abort()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("abort did not free the run")
	}

	x = newExtSession(t, `export default (pi: any) => pi.on("message_end", async (event: any) => {
		if (event.message.role !== "assistant") return;
		await new Promise(r => setTimeout(r, 20));
		return { message: { ...event.message, content: [{ type: "text", text: "cut short" }] } };
	});`, okReply)
	aborted, cancel := context.WithCancel(context.Background())
	cancel()
	got, _ := json.Marshal(x.replaceFinishedMessage(okReply(nil, 0), aborted))
	if !strings.Contains(string(got), "cut short") {
		t.Errorf("message after abort = %s", got)
	}
}

// A session disposed while a run is finishing must not crash the process.
func TestEventsAfterDispose(t *testing.T) {
	x := newExtSession(t, `export default (pi: any) => {
		pi.on("message_end", () => {});
		pi.on("agent_end", () => {});
	};`, okReply)
	block := make(chan struct{})
	x.enqueueEvent(func() { <-block })
	x.handleAgentEvent(sdk.EventAgentEnd{}, context.Background()) // queued before, delivered after
	x.Dispose()
	close(block)
	x.handleAgentEvent(sdk.EventAgentEnd{}, context.Background())
	msg := okReply(nil, 0)
	if got := x.replaceFinishedMessage(msg, context.Background()); !reflect.DeepEqual(got, msg) {
		t.Errorf("got %v", got)
	}
}

func TestToolResultHookContent(t *testing.T) {
	var toolCall *llm.ToolCall
	reply := func(_ context.Context, n int) llm.AssistantMessage {
		if n > 1 {
			return okReply(nil, n)
		}
		return llm.AssistantMessage{Role: llm.RoleAssistant, StopReason: llm.StopReasonToolUse, Content: []llm.ContentBlock{toolCall}}
	}
	x := newExtSession(t, `export default (pi: any) => pi.on("tool_result", (event: any) => {
		switch (event.input.do) {
			case "edit": return { content: [
				{ type: "text", text: event.content[0].text + "!" },
				{ type: "image", data: "AAAA", mimeType: "image/png" },
				{ type: "odd" },
			], isError: true };
			case "empty": return { content: [] };
			case "details": return { details: { n: 1 } };
		}
	});`, reply)
	// The hook lives inside the agent; run it through a tool call.
	run := func(do string) string {
		x.Agent.SetTools([]sdk.AgentTool[any]{{Name: "t", Execute: func(string, any, context.Context, sdk.AgentToolUpdateCallback[any]) (sdk.AgentToolResult[any], error) {
			return sdk.AgentToolResult[any]{Content: textBlocks("out"), Details: map[string]any{"n": 0}}, nil
		}}})
		x.Agent.SetMessages([]sdk.AgentMessage{})
		x.requests = nil
		toolCall = &llm.ToolCall{Type: "toolCall", ID: "c1", Name: "t", Arguments: map[string]any{"do": do}}
		x.prompt(t, "go")
		for _, m := range x.Agent.Messages() {
			if tr, ok := m.(llm.ToolResultMessage[any]); ok {
				b, _ := json.Marshal(tr)
				return string(b)
			}
		}
		t.Fatalf("no tool result for %s", do)
		return ""
	}
	for do, want := range map[string][]string{
		"edit":    {`"text":"out!"`, `"type":"image"`, `"data":"AAAA"`, `{\"type\":\"odd\"}`, `"isError":true`, `"n":0`},
		"empty":   {`"content":[]`, `"isError":false`},
		"details": {`"text":"out"`, `"n":1`},
		"nothing": {`"text":"out"`, `"n":0`, `"isError":false`},
	} {
		got := run(do)
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %s, want %s", do, got, w)
			}
		}
	}
}

func TestExtensionMessageRoundTrip(t *testing.T) {
	code := 3
	details := any(map[string]any{"k": "v"})
	for _, m := range []sdk.AgentMessage{
		llm.UserMessage{Role: llm.RoleUser, Content: append(textBlocks("hi"), llm.ImageContent{Type: "image", Data: "AA", MimeType: "image/png"}), Timestamp: 1766361600000},
		llm.AssistantMessage{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.ThinkingContent{Type: "thinking", Thinking: "hm"},
			&llm.ToolCall{Type: "toolCall", ID: "1", Name: "t", Arguments: map[string]any{"a": "b"}},
		}, Model: "m", StopReason: llm.StopReasonToolUse, Timestamp: 2},
		llm.ToolResultMessage[any]{Role: llm.RoleTool, ToolCallID: "1", ToolName: "t", Content: textBlocks("r"), Details: &details, IsError: true, Timestamp: 3},
		BashExecutionMessage{Command: "ls", Output: "x", ExitCode: &code, Cancelled: true, Truncated: true, FullOutputPath: "/p", Timestamp: 4, ExcludeFromContext: true},
		CustomMessage{CustomType: "note", Content: "text", Display: true, Details: details, Timestamp: 5},
		CustomMessage{CustomType: "note", Content: textBlocks("blocks"), Timestamp: 6},
		BranchSummaryMessage{Summary: "s", FromID: "id", Timestamp: 7},
		CompactionSummaryMessage{Summary: "s", TokensBefore: 9, Timestamp: 8},
	} {
		// What a handler that returns the event's message unchanged sends back.
		var v any = m
		if j, ok := v.(extensions.JSValuer); ok {
			v = j.JSValue()
		}
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var fromJS any
		json.Unmarshal(b, &fromJS)
		if role, _ := fromJS.(map[string]any)["role"].(string); role == "" {
			t.Errorf("%T has no role for JS: %s", m, b)
		}
		got, err := messageFromExtension(fromJS)
		if err != nil {
			t.Errorf("%T: %v", m, err)
		} else if !reflect.DeepEqual(got, m) {
			t.Errorf("%T:\n got %#v\nwant %#v", m, got, m)
		}
	}
}

func TestExtensionMessageForms(t *testing.T) {
	parse := func(s string) (sdk.AgentMessage, error) {
		var v any
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			t.Fatal(err)
		}
		return messageFromExtension(v)
	}
	if m, err := parse(`{"role":"user","content":"hi"}`); err != nil || !reflect.DeepEqual(m.(llm.UserMessage).Content, textBlocks("hi")) {
		t.Errorf("string content: %v, %v", m, err)
	}
	if m, err := parse(`{"role":"toolResult","toolCallId":"1","content":[]}`); err != nil || m.(llm.ToolResultMessage[any]).Role != llm.RoleTool {
		t.Errorf("pi's toolResult role: %v, %v", m, err)
	}
	for _, bad := range []string{
		`"text"`, `{}`, `{"role":"robot","content":"x"}`, `{"role":"user"}`, `{"role":"user","content":5}`,
		`{"role":"user","content":[{"type":"video"}]}`, `{"role":"custom","customType":"x"}`,
		`{"role":"custom","customType":"x","content":[{"type":"video"}]}`,
	} {
		if m, err := parse(bad); err == nil {
			t.Errorf("%s was accepted as %#v", bad, m)
		}
	}
	// One bad message rejects the list; a half-converted history is worse.
	if out, err := messagesFromExtension([]any{okReply(nil, 0), "junk"}); err == nil || out != nil {
		t.Errorf("list = %v, %v", out, err)
	}
}

// Block content of a custom message must survive the session file, or the model
// gets an empty message after a resume.
func TestCustomMessageBlocksSurviveDisk(t *testing.T) {
	raw, err := json.Marshal(CustomMessage{CustomType: "note", Content: textBlocks("remember")})
	if err != nil {
		t.Fatal(err)
	}
	m, err := decodeMessage(raw, false)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(ConvertToLlm([]any{m}))
	if !strings.Contains(string(b), "remember") {
		t.Errorf("model gets %s", b)
	}
}

func TestStalePanicStillReported(t *testing.T) {
	runner := extensions.NewExtensionRunner(nil, extensions.CreateExtensionRuntime(), "", nil, nil)
	defer func() {
		if recover() == nil {
			t.Error("a panic on a live runner was swallowed")
		}
	}()
	runner.IgnoreStale(func() { panic("bug") })
}
