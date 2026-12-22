package e2e

// Extensions written the way pi's are, with async functions and return values,
// running in the real binary over RPC and in print mode.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeExtensionSource(t *testing.T, source string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ext.ts")
	if err := os.WriteFile(path, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// systemText returns the text of a request's system (or developer) message.
func systemText(body map[string]any) string {
	msgs, _ := body["messages"].([]any)
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		if mm["role"] == "system" || mm["role"] == "developer" {
			return toolResultText(mm)
		}
	}
	return ""
}

func onlyToolResult(t *testing.T, body map[string]any) string {
	t.Helper()
	results := toolResultMessages(body)
	if len(results) == 0 {
		t.Fatalf("no tool result in the request: %s", messageDump(body))
	}
	return toolResultText(results[len(results)-1])
}

func requestCount(t *testing.T, srv *llmServer, n int) []map[string]any {
	t.Helper()
	bodies := srv.bodies()
	if len(bodies) != n {
		t.Fatalf("%d provider requests, want %d", len(bodies), n)
	}
	return bodies
}

const asyncToolsSource = `
const params = { type: "object", properties: {} };
const later = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

export default function (pi) {
	pi.registerTool({
		name: "fetch_it", label: "Fetch", description: "Resolves later", parameters: params,
		async execute() {
			await later(200);
			return { content: [{ type: "text", text: "async-result" }], details: {} };
		},
	});
	pi.registerTool({
		name: "break_it", label: "Break", description: "Rejects later", parameters: params,
		async execute() {
			await later(50);
			throw new Error("async-boom");
		},
	});
	pi.registerTool({
		name: "danger", label: "Danger", description: "Gated", parameters: params,
		async execute() {
			return { content: [{ type: "text", text: "danger-ran" }], details: {} };
		},
	});
	pi.on("tool_call", async (event, ctx) => {
		if (event.toolName !== "danger") return;
		await later(20);
		const ok = await ctx.ui.confirm("Danger", "Run it?");
		if (!ok) return { block: true, reason: "refused by the user" };
	});
}
`

func TestAsyncToolsAndGate(t *testing.T) {
	sb := newSandbox(t)
	call := func(id, name string) chunkGen {
		return func(map[string]any) []string { return toolCallChunks(id, name, "{}") }
	}
	srv := newLLMServer(t,
		call("c1", "fetch_it"), call("c2", "break_it"), call("c3", "danger"), call("c4", "danger"),
		func(map[string]any) []string { return textChunks("done") },
	)
	writeModelsConfig(t, sb, srv.url())
	p := startRPC(t, sb, writeExtensionSource(t, asyncToolsSource))

	p.send(map[string]any{"id": "go", "type": "prompt", "message": "go"})
	asked := map[any]bool{}
	for _, answer := range []bool{false, true} {
		req := p.pumpUntil(func(m map[string]any) bool {
			return m["type"] == "extension_ui_request" && m["method"] == "confirm" && !asked[m["id"]]
		}, rpcWait)
		if req == nil {
			t.Fatalf("the gate never asked; stderr:\n%s", p.stderr.String())
		}
		asked[req["id"]] = true
		p.respondUI(req["id"].(string), map[string]any{"confirmed": answer})
	}
	p.waitAgentEndN(t, 1, rpcWait)

	bodies := requestCount(t, srv, 5)
	for i, want := range []string{"async-result", "async-boom", "refused by the user", "danger-ran"} {
		if got := onlyToolResult(t, bodies[i+1]); !strings.Contains(got, want) {
			t.Errorf("tool result %d = %q, want it to contain %q", i+1, got, want)
		}
	}
	if got := onlyToolResult(t, bodies[3]); strings.Contains(got, "danger-ran") {
		t.Errorf("the refused tool ran: %q", got)
	}
	if errs := p.extensionErrors(); len(errs) != 0 {
		t.Errorf("extension errors: %v", errs)
	}
}

const returnValuesSource = `
export default function (pi) {
	let turn = 0;
	pi.on("input", async (event) => {
		if (event.text === "swallow") return { action: "handled" };
		return { action: "transform", text: event.text + " +input" };
	});
	pi.on("before_agent_start", async (event) => {
		turn++;
		if (turn !== 1) return;
		return {
			systemPrompt: event.systemPrompt + "\nSYSTEM-ONE",
			message: { customType: "note", content: "injected-note", display: true },
		};
	});
	pi.on("context", async (event) => {
		if (turn === 3) return { messages: [{ role: "nonsense" }] };
		return {
			messages: [...event.messages,
				{ role: "user", content: [{ type: "text", text: "from-context" }], timestamp: Date.now() }],
		};
	});
	pi.on("before_provider_request", async (event) => ({ ...event.payload, x_marker: "turn-" + turn }));
	pi.on("message_end", async (event) => {
		if (event.message.role !== "assistant") return;
		const content = event.message.content.map((c) =>
			c.type === "text" ? { ...c, text: c.text.replace("SECRET", "redacted") } : c);
		return { message: { ...event.message, content } };
	});
}
`

func TestAsyncHandlerReturnValues(t *testing.T) {
	sb := newSandbox(t)
	reply := func(text string) chunkGen {
		return func(map[string]any) []string { return textChunks(text) }
	}
	srv := newLLMServer(t, reply("the SECRET answer"), reply("second"), reply("third"))
	writeModelsConfig(t, sb, srv.url())
	p := startRPCSession(t, sb, writeExtensionSource(t, returnValuesSource))

	mustSuccess(t, p.request(t, "prompt", map[string]any{"message": "swallow"}, rpcWait), "swallowed prompt")
	for i, text := range []string{"one", "two", "three"} {
		mustSuccess(t, p.request(t, "prompt", map[string]any{"message": text}, rpcWait), "prompt "+text)
		p.waitAgentEndN(t, i+1, rpcWait)
	}

	bodies := requestCount(t, srv, 3)
	check := func(turn int, text, want string, present bool) {
		t.Helper()
		if strings.Contains(text, want) != present {
			t.Errorf("turn %d: contains %q = %v, want %v, in:\n%s", turn, want, !present, present, text)
		}
	}
	for i, body := range bodies {
		dump := messageDump(body)
		check(i+1, dump, "swallow", false)
		check(i+1, dump, []string{"one", "two", "three"}[i]+" +input", true)
		check(i+1, dump, "injected-note", true)
		// The third turn's messages cannot be decoded, so the originals go out.
		check(i+1, dump, "from-context", i < 2)
		check(i+1, systemText(body), "SYSTEM-ONE", i == 0)
		if want := []string{"turn-1", "turn-2", "turn-3"}[i]; body["x_marker"] != want {
			t.Errorf("turn %d: x_marker = %v, want %q", i+1, body["x_marker"], want)
		}
	}
	check(2, messageDump(bodies[1]), "the redacted answer", true)
	check(2, messageDump(bodies[1]), "SECRET", false)

	errs := p.extensionErrors()
	if len(errs) != 1 || errs[0]["event"] != "context" {
		t.Errorf("extension errors = %v, want one for context", errs)
	}

	state, _ := p.request(t, "get_state", nil, rpcWait)["data"].(map[string]any)
	file, _ := state["sessionFile"].(string)
	p.closeStdin()
	if err := p.waitExit(15 * time.Second); err != nil {
		t.Fatalf("exit: %v; stderr:\n%s", err, p.stderr.String())
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("session file %q: %v", file, err)
	}
	check(0, string(raw), "the redacted answer", true)
	check(0, string(raw), "SECRET", false)
	check(0, string(raw), "injected-note", true)
}

// Aborting must end a turn whose async tool never settles on its own, and leave
// the session able to run another.
func TestAbortDuringAsyncTool(t *testing.T) {
	sb := newSandbox(t)
	srv := newLLMServer(t,
		func(map[string]any) []string { return toolCallChunks("c1", "hang", "{}") },
		func(map[string]any) []string { return textChunks("alive") },
	)
	writeModelsConfig(t, sb, srv.url())
	p := startRPC(t, sb, writeExtensionSource(t, `
export default function (pi) {
	pi.registerTool({
		name: "hang", label: "Hang", description: "Never settles",
		parameters: { type: "object", properties: {} },
		async execute(id, params, signal, onUpdate, ctx) {
			signal.addEventListener("abort", () => ctx.ui.notify("saw-abort"));
			ctx.ui.notify("tool-started");
			await new Promise(() => {});
		},
	});
}
`))
	p.send(map[string]any{"id": "go", "type": "prompt", "message": "go"})
	if p.waitNotify("tool-started", rpcWait) == nil {
		t.Fatalf("the tool never started; stderr:\n%s", p.stderr.String())
	}
	p.send(map[string]any{"type": "abort"})
	if p.waitNotify("saw-abort", rpcWait) == nil {
		t.Errorf("the tool's signal never fired")
	}
	p.waitAgentEndN(t, 1, rpcWait)

	mustSuccess(t, p.request(t, "prompt", map[string]any{"message": "again"}, rpcWait), "prompt after abort")
	p.waitAgentEndN(t, 2, rpcWait)
	bodies := srv.bodies()
	if last := bodies[len(bodies)-1]; !containsText(userTexts(last), "again") {
		t.Errorf("the prompt after the abort never reached the model: %s", messageDump(last))
	}

	p.closeStdin()
	if err := p.waitExit(15 * time.Second); err != nil {
		t.Fatalf("exit: %v; stderr:\n%s", err, p.stderr.String())
	}
}

// pi.sendUserMessage returns before its turn has run, so print mode has to wait
// for that turn before it exits.
func TestPrintModeWaitsForSentMessage(t *testing.T) {
	sb := newSandbox(t)
	srv := newLLMServer(t, func(map[string]any) []string { return textChunks("reply-to-sent") })
	writeModelsConfig(t, sb, srv.url())
	res := runPrint(t, sb, writeExtensionSource(t, `
export default function (pi) {
	pi.registerCommand("ask", {
		description: "Sends a message",
		handler: async () => { pi.sendUserMessage("sent-by-extension"); },
	});
}
`), "/ask")
	if res.code != 0 {
		t.Fatalf("exit %d; stderr:\n%s", res.code, res.stderr)
	}
	bodies := requestCount(t, srv, 1)
	if !containsText(userTexts(bodies[0]), "sent-by-extension") {
		t.Errorf("request lacks the sent message: %s", messageDump(bodies[0]))
	}
	if !strings.Contains(res.stdout, "reply-to-sent") {
		t.Errorf("stdout = %q, want the reply", res.stdout)
	}
}
