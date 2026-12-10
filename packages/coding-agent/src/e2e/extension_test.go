package e2e

// The demo extension fixture and the scenarios (roadmap E1):
//
//   S1 registration: command catalog + bridged provider availability +
//      session_start event with a live UI — through the real binary.
//   S2 command path: /e2e-echo drives ctx.ui.notify, pi.exec (real
//      subprocess: the binary itself --version), the waitForIdle action shim,
//      and a GOOS-appropriate shell sentinel write; /e2e-ask round-trips the
//      RPC extension_ui input dialog.
//   S3 agent turn: the scripted provider requests a tool_call; the REAL agent
//      loop executes the extension tool through the real runner bridges; the
//      tool's returned pins (arg-3 signal facade shape, params, ctx.cwd) come
//      back as the tool result and are echoed by the scripted second response.
//   S4 print mode: the same turn headless via -p; stdout carries the final
//      assistant text.
//   S5 broken fixture: a throwing factory fails startup with exit 1 and the
//      "Failed to load extension" diagnostic (DiagnosticError is fatal).
//   S6 abort: RPC abort mid-turn; clean state and clean exit at EOF.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// ============================================================================
// Fixture
// ============================================================================

// writeExtension generates the demo extension (.ts — esbuild transpiles the
// export default) with the sandbox paths interpolated (forward slashes, so
// nothing needs escaping inside JS string literals).
func writeExtension(t *testing.T, sentinel string) string {
	t.Helper()
	// No shell quoting games: os/exec arg-escapes each argv element, and a
	// quoted `echo done > path` string trips cmd.exe's /c quote heuristics
	// (exit 0, no file). `copy nul <path>` / `touch <path>` take the target
	// as a plain argument.
	// Interpolate the sentinel INTO the shell command FIRST — Replacer does
	// not rescan replacement text, so a __SENTINEL__ inside __SHELLCMD__
	// would otherwise stay a literal (cmd happily created a file literally
	// named "__SENTINEL__"). Windows: cmd's parser reads forward slashes in
	// the copy target as switches (exit 1, no file) — use real backslashes,
	// JS-escaped.
	shellExec := `pi.exec("touch", ["__SENTINEL__"])`
	if runtime.GOOS == "windows" {
		shellExec = `pi.exec("cmd.exe", ["/c", "copy", "/y", "nul", "__SENTINEL__"])`
		shellExec = strings.ReplaceAll(shellExec, "__SENTINEL__", strings.ReplaceAll(sentinel, `\`, `\\`))
	} else {
		shellExec = strings.ReplaceAll(shellExec, "__SENTINEL__", slash(sentinel))
	}
	src := `export default function (pi) {
  var BIN = "__BIN__";

  pi.on("session_start", function (event, ctx) {
    ctx.ui.notify("e2e-loaded:" + (event && event.reason ? event.reason : "?"));
    var w = __SHELLCMD__;
    ctx.ui.notify("LOADED_WRITE:" + w.code);
  });

  pi.registerTool({
    name: "e2e_tool",
    label: "E2E Tool",
    description: "Reports its bridge shape",
    parameters: {
      type: "object",
      properties: {
        target: { type: "string", description: "who to ping" },
        sleepMs: { type: "number", description: "busy-wait before answering (keeps the tool in flight)" }
      },
      required: ["target"]
    },
    execute: function (toolCallId, params, signal, onUpdate, ctx) {
      var sleepMs = params && params.sleepMs ? params.sleepMs : 0;
      var until = Date.now() + sleepMs;
      while (Date.now() < until) {}
      var info = {
        idPrefix: String(toolCallId).slice(0, 5),
        params: params,
        signalType: typeof signal,
        signalAborted: signal ? signal.aborted : "absent",
        signalListener: signal ? typeof signal.addEventListener : "absent",
        onUpdateIsNull: onUpdate === null,
        ctxCwd: ctx ? ctx.cwd : "absent"
      };
      return {
        content: [{ type: "text", text: "E2E_RESULT:" + JSON.stringify(info) }],
        details: { ok: true }
      };
    }
  });

  pi.registerCommand("e2e-echo", {
    description: "E2E echo",
    handler: function (args, ctx) {
      ctx.ui.notify("ARGS:" + args);
      ctx.ui.notify("CWD:" + ctx.cwd);
      var r = pi.exec(BIN, ["--version"]);
      ctx.ui.notify("EXEC:" + JSON.stringify({ code: r.code, killed: r.killed, stdoutLen: String(r.stdout).length }));
      ctx.waitForIdle().then(function () {
        ctx.ui.notify("IDLE_OK");
      });
      var w = __SHELLCMD__;
      ctx.ui.notify("WRITE:" + w.code);
    }
  });

  pi.registerCommand("e2e-ask", {
    description: "E2E input round-trip",
    handler: function (args, ctx) {
      ctx.ui.input("question", "placeholder").then(function (ans) {
        ctx.ui.notify("ANSWER:" + ans);
      });
    }
  });

  pi.registerProvider("e2e-provider", {
    name: "E2E Provider",
    baseUrl: "http://127.0.0.1:9/v1",
    api: "openai-completions",
    models: [{ id: "e2e-ext-model", name: "E2E Ext Model", contextWindow: 8192, maxTokens: 2048 }],
    oauth: {
      name: "E2E OAuth",
      usesCallbackServer: false,
      login: function (callbacks) {
        return callbacks.onPrompt({ message: "code:" }).then(function (code) {
          return { refresh: "r-" + code, access: "a-" + code, expires: 9999999999999 };
        });
      }
    }
  });
}
`
	repl := strings.NewReplacer(
		"__BIN__", slash(binaryPath),
		"__SHELLCMD__", shellExec,
	)
	path := filepath.Join(t.TempDir(), "e2e-extension.ts")
	if err := os.WriteFile(path, []byte(repl.Replace(src)), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// mustSuccess asserts an RPC response envelope.
func mustSuccess(t *testing.T, resp map[string]any, what string) {
	t.Helper()
	if s, ok := resp["success"].(bool); !ok || !s {
		t.Fatalf("%s failed: %v", what, resp)
	}
}

func dataJSON(t *testing.T, resp map[string]any) string {
	t.Helper()
	b, err := json.Marshal(resp["data"])
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// notifyMessage extracts a notify request's message.
func notifyMessage(m map[string]any) string {
	s, _ := m["message"].(string)
	return s
}

// ============================================================================
// S1 + S2 — registration, command path, exec, action shim, input dialog
// ============================================================================

func TestRPCRegistrationCommandsAndDialogs(t *testing.T) {
	sb := newSandbox(t)
	// Commands make no LLM calls; models.json only needs to resolve --model.
	writeModelsConfig(t, sb, "http://127.0.0.1:1/chat/completions")
	// TS-faithful availability: an oauth provider's models are hidden until
	// auth exists (hasConfiguredAuth = authStorage.hasAuth || apiKey), so the
	// sandbox's auth.json is seeded with fake creds for the bridged provider
	// BEFORE startup (temp dir — never the real ~/.ycode).
	if err := os.WriteFile(filepath.Join(sb.agentDir, "auth.json"),
		[]byte(`{"e2e-provider":{"type":"oauth","refresh":"seed-r","access":"seed-a","expires":9999999999999}}`),
		0o600); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(sb.projectDir, "sentinel.txt")
	extPath := writeExtension(t, sentinel)

	p := startRPC(t, sb, extPath)

	// --- S1: registration surfaced through the real binary ---
	resp := p.request(t, "get_commands", nil, rpcWait)
	mustSuccess(t, resp, "get_commands")
	cmds := dataJSON(t, resp)
	if !strings.Contains(cmds, `"e2e-echo"`) || !strings.Contains(cmds, `"e2e-ask"`) {
		t.Fatalf("get_commands missing extension commands: %s", cmds)
	}
	if !strings.Contains(cmds, `"extension"`) {
		t.Fatalf("command source is not extension: %s", cmds)
	}

	// Bridged provider: the F3 flush chain (JS handles → adapter → registry)
	// must make its model visible once auth exists (seeded above).
	avail := p.request(t, "get_available_models", nil, rpcWait)
	mustSuccess(t, avail, "get_available_models")
	models := dataJSON(t, avail)
	if !strings.Contains(models, "e2e-model") {
		t.Fatalf("models.json provider model not in available models: %s", models)
	}
	if !strings.Contains(models, "e2e-ext-model") {
		t.Fatalf("bridged provider model not in available models (seeded auth): %s", models)
	}

	// session_start fired with a live ui context.
	if m := p.waitNotify("e2e-loaded", rpcWait); m == nil {
		p.mu.Lock()
		seen := make([]string, 0, len(p.history))
		for _, h := range p.history {
			t, _ := h["type"].(string)
			mt, _ := h["method"].(string)
			et, _ := h["EventType"].(string)
			seen = append(seen, t+"/"+mt+"/"+et)
		}
		p.mu.Unlock()
		_, statErr := os.Stat(sentinel)
		t.Fatalf("session_start notify missing; line types=%v; extensionErrors=%v; sentinelErr=%v; stderr:\n%s",
			seen, p.extensionErrors(), statErr, p.stderr.String())
	}

	// --- S2: the command path ---
	cmdResp := p.request(t, "prompt", map[string]any{"message": "/e2e-echo hello world"}, rpcWait)
	mustSuccess(t, cmdResp, "prompt /e2e-echo")

	if m := p.waitNotify("ARGS:hello world", rpcWait); m == nil {
		t.Fatalf("ARGS notify missing; stderr:\n%s", p.stderr.String())
	}
	if m := p.waitNotify("CWD:"+sb.projectDir, rpcWait); m == nil {
		t.Fatalf("CWD notify missing (want %s); stderr:\n%s", sb.projectDir, p.stderr.String())
	}

	// pi.exec runs the REAL binary (--version) as a subprocess.
	m := p.waitNotify("EXEC:", rpcWait)
	if m == nil {
		t.Fatalf("EXEC notify missing; stderr:\n%s", p.stderr.String())
	}
	var execRes struct {
		Code      float64 `json:"code"`
		Killed    bool    `json:"killed"`
		StdoutLen float64 `json:"stdoutLen"`
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(notifyMessage(m), "EXEC:")), &execRes); err != nil {
		t.Fatalf("EXEC payload: %v (%s)", err, notifyMessage(m))
	}
	if execRes.Code != 0 || execRes.Killed || execRes.StdoutLen <= 0 {
		t.Fatalf("pi.exec --version: %+v", execRes)
	}

	// The action shim resolved and the shell sentinel write exited 0.
	if m := p.waitNotify("IDLE_OK", rpcWait); m == nil {
		t.Fatalf("waitForIdle never resolved; stderr:\n%s", p.stderr.String())
	}
	if m := p.waitNotify("WRITE:0", rpcWait); m == nil {
		p.mu.Lock()
		var notes []string
		for _, h := range p.history {
			if h["type"] == "extension_ui_request" && h["method"] == "notify" {
				notes = append(notes, fmt.Sprint(h["message"]))
			}
		}
		p.mu.Unlock()
		_, statErr := os.Stat(sentinel)
		t.Fatalf("WRITE notify missing; notifies=%v; sentinelErr=%v; stderr:\n%s", notes, statErr, p.stderr.String())
	}
	pollFile(t, sentinel, 15*time.Second)

	// --- S2b: the RPC extension_ui input dialog round-trip ---
	p.send(map[string]any{"id": "ask-1", "type": "prompt", "message": "/e2e-ask"})
	req := p.waitUIRequest("input", rpcWait)
	if req == nil {
		t.Fatalf("no extension_ui input request; stderr:\n%s", p.stderr.String())
	}
	p.respondUI(fmt.Sprint(req["id"]), map[string]any{"value": "the-code-42"})
	if m := p.waitNotify("ANSWER:the-code-42", rpcWait); m == nil {
		t.Fatalf("ANSWER notify missing; stderr:\n%s", p.stderr.String())
	}

	// No extension errors anywhere in the run, and a clean exit at EOF.
	if errs := p.extensionErrors(); len(errs) > 0 {
		t.Fatalf("extension_error lines: %v", errs)
	}
	p.closeStdin()
	if err := p.waitExit(15 * time.Second); err != nil {
		t.Fatalf("exit: %v; stderr:\n%s", err, p.stderr.String())
	}
}

// ============================================================================
// S3 — agent turn: tool_call → extension tool via the real loop → result echo
// ============================================================================

func TestRPCAgentTurnToolBridge(t *testing.T) {
	sb := newSandbox(t)
	const toolID = "call_e2e_1"

	srv := newLLMServer(t,
		func(body map[string]any) []string {
			// req1 must carry the extension tool on the wire.
			if !contains(toolNames(body), "e2e_tool") {
				t.Errorf("request 1 tools = %v, want e2e_tool", toolNames(body))
			}
			return toolCallChunks(toolID, "e2e_tool", `{"target":"world"}`)
		},
		func(body map[string]any) []string {
			// req2 must carry the tool result; echo it as the final text.
			trs := toolResultMessages(body)
			if len(trs) == 0 {
				t.Errorf("request 2 has no role:tool message; messages=%v", body["messages"])
				return textChunks("TOOL_SAID:MISSING")
			}
			if id, _ := trs[0]["tool_call_id"].(string); id != toolID {
				t.Errorf("tool_call_id = %q, want %q", id, toolID)
			}
			return textChunks("TOOL_SAID:" + toolResultText(trs[0]))
		})
	writeModelsConfig(t, sb, srv.url())
	extPath := writeExtension(t, filepath.Join(sb.projectDir, "sentinel.txt"))

	p := startRPC(t, sb, extPath)
	// The RPC prompt responds at PREFLIGHT (fire-and-forget — TS rpc-mode
	// semantics); turn completion arrives as the AgentSessionEvent stream
	// (PascalCase wire keys — AgentSessionEvent has no json tags). Wait for
	// the turn_end event, then read the settled transcript.
	p.send(map[string]any{"id": "prompt-1", "type": "prompt", "message": "use the e2e tool"})
	// A tool turn emits a turn_end PER STREAM ROUND; the run completes with
	// agent_end. Wait for that before reading the settled transcript.
	if p.pumpUntil(func(m map[string]any) bool {
		return m["EventType"] == "agent_end"
	}, 60*time.Second) == nil {
		t.Fatalf("no agent_end event; stderr:\n%s", p.stderr.String())
	}
	if resp := p.waitResponse("prompt-1", rpcWait); resp == nil {
		t.Fatalf("no prompt response; stderr:\n%s", p.stderr.String())
	}

	// The scripted final text echoed the tool result — which carries the
	// bridge pins from inside the real agent loop.
	last := p.request(t, "get_last_assistant_text", nil, rpcWait)
	mustSuccess(t, last, "get_last_assistant_text")
	text, _ := last["data"].(map[string]any)["text"].(string)
	if !strings.Contains(text, "TOOL_SAID:E2E_RESULT:") {
		dbg := p.request(t, "get_messages", nil, rpcWait)
		t.Fatalf("final text missing tool echo: %q; messages=%s", text, dataJSON(t, dbg))
	}
	for _, want := range []string{
		`"params":{"target":"world"}`,
		`"signalAborted":false`,
		`"signalListener":"function"`,
		`"onUpdateIsNull":true`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("tool result missing %s in: %q", want, text)
		}
	}
	// The tool result text is JSON — on Windows the dir's backslashes appear
	// escaped (\\) inside it.
	if want := strings.ReplaceAll(sb.projectDir, `\`, `\\`); !strings.Contains(text, want) {
		t.Fatalf("tool result missing ctx.cwd (%s) in: %q", sb.projectDir, text)
	}

	// The transcript carries the tool result message.
	msgs := p.request(t, "get_messages", nil, rpcWait)
	mustSuccess(t, msgs, "get_messages")
	mb := dataJSON(t, msgs)
	if !strings.Contains(mb, "E2E_RESULT:") {
		t.Fatalf("transcript missing tool result content")
	}

	if errs := p.extensionErrors(); len(errs) > 0 {
		t.Fatalf("extension_error lines: %v", errs)
	}
	p.closeStdin()
	if err := p.waitExit(15 * time.Second); err != nil {
		t.Fatalf("exit: %v; stderr:\n%s", err, p.stderr.String())
	}
}

// contains is a tiny helper (avoid importing slices for one call).
func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// toolResultText flattens a wire tool message's content to text. The
// transcript's toolResult content nests (the ToolResponse object wraps the
// content blocks), so walk the structure collecting every "text" string.
func toolResultText(msg map[string]any) string {
	var sb strings.Builder
	var walk func(v any)
	walk = func(v any) {
		switch c := v.(type) {
		case string:
			sb.WriteString(c)
		case []any:
			for _, e := range c {
				walk(e)
			}
		case map[string]any:
			if t, ok := c["text"].(string); ok {
				sb.WriteString(t)
			}
			for _, e := range c {
				walk(e)
			}
		}
	}
	walk(msg["content"])
	return sb.String()
}

// ============================================================================
// S4 — print mode full turn
// ============================================================================

func TestPrintModeAgentTurn(t *testing.T) {
	sb := newSandbox(t)
	const toolID = "call_e2e_p1"
	srv := newLLMServer(t,
		func(body map[string]any) []string {
			return toolCallChunks(toolID, "e2e_tool", `{"target":"print"}`)
		},
		func(body map[string]any) []string {
			trs := toolResultMessages(body)
			if len(trs) == 0 {
				return textChunks("PRINT_MISSING")
			}
			return textChunks("PRINT_DONE:" + toolResultText(trs[0]))
		})
	writeModelsConfig(t, sb, srv.url())
	extPath := writeExtension(t, filepath.Join(sb.projectDir, "sentinel.txt"))

	res := runPrint(t, sb, extPath, "use the e2e tool")
	if res.code != 0 {
		t.Fatalf("print exit %d; stderr:\n%s\nstdout:\n%s", res.code, res.stderr, res.stdout)
	}
	if !strings.Contains(res.stdout, "PRINT_DONE:E2E_RESULT:") {
		t.Fatalf("print stdout missing tool echo: %q", res.stdout)
	}
}

// ============================================================================
// S5 — broken fixture: factory throw is a fatal startup diagnostic
// ============================================================================

func TestBrokenExtensionFailsStartup(t *testing.T) {
	sb := newSandbox(t)
	writeModelsConfig(t, sb, "http://127.0.0.1:1/chat/completions")
	ext := filepath.Join(t.TempDir(), "broken.ts")
	if err := os.WriteFile(ext, []byte("export default function (pi) { throw new Error('boom-e2e'); }"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := runPrint(t, sb, ext, "hi")
	if res.code != 1 {
		t.Fatalf("broken extension: exit %d, want 1; stderr:\n%s", res.code, res.stderr)
	}
	if !strings.Contains(res.stderr, "Failed to load extension") || !strings.Contains(res.stderr, "boom-e2e") {
		t.Fatalf("broken extension stderr missing diagnostic:\n%s", res.stderr)
	}
}

// ============================================================================
// S6 — RPC abort mid-turn: clean state, clean exit
// ============================================================================

func TestRPCAbortMidTurn(t *testing.T) {
	sb := newSandbox(t)
	srv := newLLMServer(t, func(body map[string]any) []string {
		time.Sleep(3 * time.Second) // the turn is still streaming when we abort
		return textChunks("never seen")
	})
	writeModelsConfig(t, sb, srv.url())
	extPath := writeExtension(t, filepath.Join(sb.projectDir, "sentinel.txt"))

	p := startRPC(t, sb, extPath)
	p.send(map[string]any{"id": "slow-1", "type": "prompt", "message": "slow turn"})
	// Wait for the preflight response (the turn is now streaming), then abort.
	if resp := p.waitResponse("slow-1", rpcWait); resp == nil {
		t.Fatalf("no preflight response; stderr:\n%s", p.stderr.String())
	}
	time.Sleep(300 * time.Millisecond)
	p.send(map[string]any{"type": "abort"})

	// The aborted turn still settles: a turn_end event arrives and the state
	// leaves isStreaming.
	if p.pumpUntil(func(m map[string]any) bool {
		return m["EventType"] == "turn_end"
	}, rpcWait) == nil {
		t.Fatalf("no turn_end after abort; stderr:\n%s", p.stderr.String())
	}
	st := p.request(t, "get_state", nil, rpcWait)
	mustSuccess(t, st, "get_state after abort")
	if sd, _ := st["data"].(map[string]any); sd != nil {
		if streaming, _ := sd["isStreaming"].(bool); streaming {
			t.Fatalf("still streaming after abort: %v", sd)
		}
	}

	p.closeStdin()
	if err := p.waitExit(15 * time.Second); err != nil {
		t.Fatalf("exit after abort: %v; stderr:\n%s", err, p.stderr.String())
	}
}
