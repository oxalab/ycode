package extensions

// js_async_test.go — async execute functions, handlers, factories and timers
// against the real JS runtime (js_async.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// jsHost is one runner over real TS extensions, with its error reports.
type jsHost struct {
	*ExtensionRunner
	jrt    *JSRuntime
	exts   []*Extension
	mu     sync.Mutex
	errors []ExtensionError
	notes  chan string
}

func newJSHost(t *testing.T, sources ...string) *jsHost {
	t.Helper()
	dir := t.TempDir()
	var paths []string
	for i, src := range sources {
		p := filepath.Join(dir, fmt.Sprintf("ext%d.ts", i))
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	res := LoadExtensions(paths, dir, nil)
	if len(res.Errors) > 0 {
		t.Fatalf("load: %+v", res.Errors)
	}
	h := &jsHost{jrt: res.JSRuntime.(*JSRuntime), exts: res.Extensions, notes: make(chan string, 64)}
	t.Cleanup(h.jrt.Close)
	h.ExtensionRunner = NewExtensionRunner(res.Extensions, res.Runtime, dir, nil, nil)
	h.SetUIContext(&ExtensionUIContext{
		Notify:  func(msg, _ string) { h.notes <- msg },
		Confirm: func(_, _ string, _ int) (bool, error) { return false, nil },
	})
	h.OnError(func(e ExtensionError) {
		h.mu.Lock()
		h.errors = append(h.errors, e)
		h.mu.Unlock()
	})
	h.jrt.SetErrorHandler(h.EmitError)
	return h
}

func (h *jsHost) reported() []ExtensionError {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]ExtensionError(nil), h.errors...)
}

func (h *jsHost) waitError(t *testing.T, contains string) ExtensionError {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, e := range h.reported() {
			if strings.Contains(e.Error, contains) {
				return e
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no error containing %q; got %+v", contains, h.reported())
	return ExtensionError{}
}

func (h *jsHost) waitNote(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-h.notes:
		if got != want {
			t.Fatalf("notify = %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no notify %q", want)
	}
}

func (h *jsHost) execute(ctx context.Context, tool, args string) (any, error) {
	return h.exts[0].Tools[tool].Definition.Execute(ctx, json.RawMessage(args))
}

// finishes fails the test, instead of hanging it, when fn does not return.
func finishes(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not return", what)
	}
}

func toolText(t *testing.T, v any) string {
	t.Helper()
	m, _ := v.(map[string]any)
	blocks, _ := m["content"].([]any)
	if len(blocks) != 1 {
		t.Fatalf("tool result = %#v, want one content block", v)
	}
	b, _ := blocks[0].(map[string]any)
	s, _ := b["text"].(string)
	return s
}

const sleepFn = `const sleep = (ms: number) => new Promise<void>(r => setTimeout(r, ms));
const text = (s: string) => ({ content: [{ type: "text", text: s }], details: {} });
`

func TestAsyncExecute(t *testing.T) {
	h := newJSHost(t, sleepFn+`export default (pi: any) => {
		const tool = (name: string, execute: any) => pi.registerTool({ name, description: name, parameters: {}, execute });
		tool("plain", async (_id: string, p: any) => text("got " + p.x));
		tool("slow", async (_id: string, p: any) => { await sleep(20); await sleep(20); return text("slow " + p.x); });
		tool("throws", async () => { throw new Error("no such host"); });
		tool("lateThrow", async () => { await sleep(10); throw new Error("late failure"); });
		tool("syncThrow", () => { throw new Error("sync failure"); });
		tool("rejectString", () => Promise.reject("just text"));
		tool("circular", async () => { const a: any = {}; a.a = a; return a; });
		tool("thenable", () => ({ then(ok: any) { ok(text("custom")); } }));
	};`)
	finishes(t, "execute", func() {
		for tool, want := range map[string]string{"plain": "got 7", "slow": "slow 7", "thenable": "custom"} {
			out, err := h.execute(context.Background(), tool, `{"x":7}`)
			if err != nil {
				t.Errorf("%s: %v", tool, err)
				continue
			}
			if got := toolText(t, out); got != want {
				t.Errorf("%s = %q, want %q", tool, got, want)
			}
		}
		// The model sees the bare message, as in pi.
		for tool, want := range map[string]string{
			"throws": "no such host", "lateThrow": "late failure",
			"syncThrow": "sync failure", "rejectString": "just text",
		} {
			out, err := h.execute(context.Background(), tool, `{}`)
			if err == nil || err.Error() != want {
				t.Errorf("%s: out=%v err=%v, want error %q", tool, out, err, want)
			}
		}
		if _, err := h.execute(context.Background(), "circular", `{}`); err == nil {
			t.Error("a result that cannot be serialized must be an error")
		}
	})
	if h.jrt.IsPoisoned() {
		t.Error("runtime poisoned")
	}
}

func TestAsyncExecuteAbort(t *testing.T) {
	h := newJSHost(t, sleepFn+`export default (pi: any) => {
		pi.registerTool({ name: "hang", description: "", parameters: {},
			execute: (_id: string, _p: any, signal: any, _u: any, ctx: any) => new Promise(() => {
				signal.addEventListener("abort", () => ctx.ui.notify("cleanup"));
				ctx.ui.notify("started");
			}) });
		pi.registerTool({ name: "ok", description: "", parameters: {}, execute: async () => text("fine") });
	};`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.jrt.SetToolCtxProvider(func() map[string]any {
		m := h.CreateContext()
		m["signal"] = ctx
		return m
	})
	finishes(t, "aborted execute", func() {
		go func() { h.waitNote(t, "started"); cancel() }()
		_, err := h.execute(ctx, "hang", `{}`)
		if err == nil || err.Error() != "Operation aborted" {
			t.Errorf("err = %v, want Operation aborted", err)
		}
		h.waitNote(t, "cleanup") // the tool's own listener still fires
	})
	h.jrt.async.mu.Lock()
	pending := len(h.jrt.async.calls)
	h.jrt.async.mu.Unlock()
	if pending != 0 {
		t.Errorf("%d calls still registered after the abort", pending)
	}
	if out, err := h.execute(context.Background(), "ok", `{}`); err != nil || toolText(t, out) != "fine" {
		t.Errorf("runtime unusable after an abort: %v %v", out, err)
	}
}

func TestCloseEndsPendingCall(t *testing.T) {
	h := newJSHost(t, `export default (pi: any) => {
		pi.registerTool({ name: "hang", description: "", parameters: {},
			execute: (_i: any, _p: any, _s: any, _u: any, ctx: any) => { ctx.ui.notify("started"); return new Promise(() => {}); } });
	};`)
	h.jrt.SetToolCtxProvider(h.CreateContext)
	finishes(t, "execute on a closed runtime", func() {
		go func() { h.waitNote(t, "started"); h.jrt.Close() }()
		if _, err := h.execute(context.Background(), "hang", `{}`); err == nil {
			t.Error("want an error once the runtime is closed")
		}
	})
}

// While one call waits, the runtime must stay usable: parallel tool calls and
// event handlers share it.
func TestPendingCallDoesNotBlockOthers(t *testing.T) {
	h := newJSHost(t, sleepFn+`let release: any;
	export default (pi: any) => {
		pi.registerTool({ name: "wait", description: "", parameters: {},
			execute: async (_i: any, _p: any, _s: any, _u: any, ctx: any) => {
				const p = new Promise(r => { release = r; });
				ctx.ui.notify("waiting");
				return text("released by " + await p);
			} });
		pi.on("tool_call", async (e: any) => { release(e.toolName); return { block: true, reason: "x" }; });
	};`)
	h.jrt.SetToolCtxProvider(h.CreateContext)
	finishes(t, "two overlapping calls", func() {
		go func() {
			h.waitNote(t, "waiting")
			if r, _ := h.EmitToolCall(context.Background(), &ToolCallEvent{Type: "tool_call", ToolName: "bash"}); r == nil || !r.Block {
				t.Errorf("tool_call result = %+v", r)
			}
		}()
		out, err := h.execute(context.Background(), "wait", `{}`)
		if err != nil {
			t.Fatal(err)
		}
		if got := toolText(t, out); got != "released by bash" {
			t.Errorf("text = %q", got)
		}
	})
}

// Handlers fired from several goroutines while timers run: every JS value must
// be built under the runtime's lock.
func TestConcurrentCallsWithTimers(t *testing.T) {
	h := newJSHost(t, sleepFn+`export default (pi: any) => {
		pi.registerTool({ name: "t", description: "", parameters: {},
			execute: async (_i: any, p: any) => { await sleep(1 + p.n % 5); return text("n" + p.n); } });
	};`)
	h.jrt.SetToolCtxProvider(h.CreateContext)
	finishes(t, "concurrent calls", func() {
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 20; i++ {
					n := g*100 + i
					out, err := h.execute(context.Background(), "t", fmt.Sprintf(`{"n":%d}`, n))
					if err != nil {
						t.Errorf("n=%d: %v", n, err)
						return
					}
					if got := toolText(t, out); got != fmt.Sprintf("n%d", n) {
						t.Errorf("n=%d got %q", n, got)
					}
				}
			}()
		}
		wg.Wait()
	})
}

func TestTimers(t *testing.T) {
	h := newJSHost(t, sleepFn+`export default (pi: any) => {
		pi.registerTool({ name: "run", description: "", parameters: {}, execute: async () => {
			const log: any[] = [];
			setTimeout((a: any, b: any) => log.push("args" + a + b), 5, 1, 2);
			const dead = setTimeout(() => log.push("cleared"), 5);
			clearTimeout(dead);
			setTimeout(() => log.push("late"), 60).unref();
			let n = 0;
			const iv = setInterval(() => { log.push("tick" + ++n); if (n === 2) clearInterval(iv); }, 10);
			clearTimeout(undefined);
			await sleep(150);
			return text(log.join(","));
		} });
		pi.on("agent_start", () => { setTimeout(() => { throw new Error("timer broke"); }, 1); });
		pi.on("agent_end", () => { setTimeout(async () => { throw new Error("async timer broke"); }, 1); });
		pi.on("turn_start", (_e: any, ctx: any) => { setInterval(() => ctx.ui.notify("beat"), 5); });
	};`)
	finishes(t, "timers", func() {
		out, err := h.execute(context.Background(), "run", `{}`)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := toolText(t, out), "args12,tick1,tick2,late"; got != want {
			t.Errorf("log = %q, want %q", got, want)
		}
	})
	h.Emit(context.Background(), map[string]any{"type": "agent_start"})
	if e := h.waitError(t, "timer broke"); e.Event != "timer" || e.Stack == "" {
		t.Errorf("report = %+v", e)
	}
	h.Emit(context.Background(), map[string]any{"type": "agent_end"})
	h.waitError(t, "async timer broke")

	h.Emit(context.Background(), map[string]any{"type": "turn_start"})
	h.waitNote(t, "beat")
	h.waitNote(t, "beat")
	h.jrt.StopIntervals()
	time.Sleep(20 * time.Millisecond) // let a callback already running finish
	for len(h.notes) > 0 {
		<-h.notes
	}
	time.Sleep(60 * time.Millisecond)
	if len(h.notes) > 0 {
		t.Error("the interval outlived StopIntervals")
	}
}

func TestAsyncFactory(t *testing.T) {
	finishes(t, "loading an async factory", func() {
		h := newJSHost(t, sleepFn+`export default async (pi: any) => {
			await sleep(10);
			pi.registerTool({ name: "late", description: "", parameters: {}, execute: async () => text("ok") });
		};`)
		if h.exts[0].Tools["late"] == nil {
			t.Error("a tool registered after an await was missed")
		}
		p := filepath.Join(t.TempDir(), "bad.ts")
		os.WriteFile(p, []byte(`export default async () => { throw new Error("setup failed"); }`), 0o644)
		res := LoadExtensions([]string{p}, t.TempDir(), nil)
		if len(res.Errors) != 1 || !strings.Contains(res.Errors[0].Error, "setup failed") {
			t.Errorf("load errors = %+v, want setup failed", res.Errors)
		}
	})
}

func TestAsyncToolCallGate(t *testing.T) {
	h := newJSHost(t, sleepFn+`export default (pi: any) => {
		pi.on("tool_call", async (e: any, ctx: any) => {
			if (e.toolName === "plain") return { block: true, reason: "plain" };
			if (e.toolName === "timer") { await sleep(10); return { block: true, reason: "timer" }; }
			if (e.toolName === "ask") {
				if (!await ctx.ui.confirm("Run?", JSON.stringify(e.input))) return { block: true, reason: "denied " + e.input.command };
			}
			if (e.toolName === "reject") { await sleep(1); throw new Error("gate broke"); }
			if (e.toolName === "throw") throw new Error("gate threw");
		});
	};`)
	call := func(name string) (*ToolCallEventResult, error) {
		return h.EmitToolCall(context.Background(), &ToolCallEvent{Type: "tool_call", ToolName: name, Args: map[string]any{"command": "ls"}})
	}
	finishes(t, "tool_call gate", func() {
		for name, reason := range map[string]string{"plain": "plain", "timer": "timer", "ask": "denied ls"} {
			r, err := call(name)
			if err != nil || r == nil || !r.Block || r.Reason != reason {
				t.Errorf("%s: %+v %v, want blocked with %q", name, r, err, reason)
			}
		}
		if r, err := call("other"); err != nil || (r != nil && r.Block) {
			t.Errorf("other: %+v %v, want allowed", r, err)
		}
		h.SetUIContext(&ExtensionUIContext{Confirm: func(_, _ string, _ int) (bool, error) { return true, nil }})
		if r, err := call("ask"); err != nil || (r != nil && r.Block) {
			t.Errorf("ask, confirmed: %+v %v, want allowed", r, err)
		}
		// A gate that fails must not let the call through (pi has no catch here).
		for name, msg := range map[string]string{"reject": "gate broke", "throw": "gate threw"} {
			if _, err := call(name); err == nil || !strings.Contains(err.Error(), msg) {
				t.Errorf("%s: err = %v, want %q", name, err, msg)
			}
			h.waitError(t, msg)
		}
	})
}

// The wait for an event handler ends with the run it belongs to, but a handler
// that starts after the abort is still allowed to finish.
func TestAsyncHandlerAndRunSignal(t *testing.T) {
	h := newJSHost(t, sleepFn+`export default (pi: any) => {
		pi.on("turn_end", (_e: any, ctx: any) => { ctx.ui.notify("in"); return new Promise(() => {}); });
		pi.on("agent_end", async (_e: any, ctx: any) => { await sleep(10); ctx.ui.notify("done"); });
	};`)
	run, cancel := context.WithCancel(context.Background())
	h.getSignalFn = func() context.Context { return run }
	finishes(t, "handlers around an abort", func() {
		go func() { h.waitNote(t, "in"); cancel() }()
		h.Emit(context.Background(), map[string]any{"type": "turn_end"})
		h.Emit(context.Background(), map[string]any{"type": "agent_end"})
		select {
		case got := <-h.notes:
			if got != "done" {
				t.Errorf("note = %q", got)
			}
		default:
			t.Error("agent_end was not awaited")
		}
	})
}

func TestAsyncCommandErrors(t *testing.T) {
	h := newJSHost(t, sleepFn+`export default (pi: any) => {
		pi.registerCommand("early", { handler: async () => { throw new Error("early"); } });
		pi.registerCommand("late", { handler: async () => { await sleep(10); throw new Error("late"); } });
	};`)
	if err := h.exts[0].Commands["early"].Handler("", context.Background()); err == nil || err.Error() != "early" {
		t.Errorf("early: %v", err)
	}
	if err := h.exts[0].Commands["late"].Handler("", context.Background()); err != nil {
		t.Errorf("late: %v, want nil (not awaited)", err)
	}
	if e := h.waitError(t, "late"); e.ExtensionPath != "command:late" || e.Event != "command" {
		t.Errorf("report = %+v", e)
	}
}

// pi.sendUserMessage is called with the runtime locked, and the turn it starts
// needs the runtime for its own events. It must return at once and deliver in
// order; WaitForSends is how print mode knows the answers are in.
func TestSendUserMessage(t *testing.T) {
	h := newJSHost(t, `export default (pi: any) => {
		pi.on("agent_start", async (_e: any, ctx: any) => { ctx.ui.notify("turn"); });
		pi.registerCommand("go", { description: "", handler: () => {
			pi.sendUserMessage("one");
			pi.sendUserMessage("bad", { not: "a list" });
			pi.sendUserMessage("two", [{ type: "image" }]);
		} });
	};`)
	var sent []string
	h.runtime.Actions = &ExtensionActions{SendUserMessage: func(text string, images []any) error {
		if _, err := h.Emit(context.Background(), map[string]any{"type": "agent_start"}); err != nil {
			return err
		}
		if text == "bad" {
			panic("cannot send")
		}
		time.Sleep(20 * time.Millisecond)
		sent = append(sent, fmt.Sprintf("%s/%d", text, len(images)))
		return nil
	}}
	finishes(t, "sendUserMessage", func() {
		if err := h.exts[0].Commands["go"].Handler("", nil); err != nil {
			t.Error(err)
		}
		h.jrt.WaitForSends()
	})
	if got := strings.Join(sent, " "); got != "one/0 two/1" {
		t.Errorf("sent %q", got)
	}
	h.waitError(t, "cannot send")
}
