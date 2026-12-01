package extensions

// js_stringify_test.go — regression net for the E1 finding: the binding's
// Value.JSONStringify() reads freed WASM heap (its C helper frees the string
// and then returns the pointer to it), which corrupted every JS→Go JSON
// bridge whose freed block got reused — detonating as
// "invalid character '\x02'" in pi.registerProvider the first time a REAL
// binary loaded a real extension. The replacement is jrt.stringifyValue
// (bootstrap __piJSONStringify + InvokeJS + the safe String() read).
//
// The churn test is the corruption killer: interleaved allocations force
// quickjs to reuse the freed blocks, so the old path corrupts reliably under
// it; the new path round-trips exactly every iteration.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/fastschema/qjs"
)

func newStringifyTestRuntime(t *testing.T) *JSRuntime {
	t.Helper()
	jrt, err := NewJSRuntime()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { jrt.Close() })
	return jrt
}

// evalStashValue evals `globalThis.__stringify_stash = (<expr>); "stashed";`
// (a non-promise completion value — the eval-await gotcha) and hands back the
// stashed value (one GET reference — the caller frees it). Caller holds
// nothing; the helper locks j.mu itself.
func evalStashValue(t *testing.T, jrt *JSRuntime, expr string) *qjs.Value {
	t.Helper()
	jrt.mu.Lock()
	defer jrt.mu.Unlock()
	var v *qjs.Value
	if err := jrt.safeCall(func() error {
		ev, err := jrt.ctx.Eval("stringify-stash.js",
			qjs.Code(`globalThis.__stringify_stash = (`+expr+`); "stashed";`), qjs.TypeGlobal())
		if ev != nil {
			ev.Free()
		}
		if err != nil {
			return err
		}
		v = jrt.ctx.Global().GetPropertyStr("__stringify_stash")
		if v == nil {
			return fmt.Errorf("stash read failed")
		}
		return nil
	}); err != nil {
		t.Fatalf("eval stash %s: %v", expr, err)
	}
	return v
}

func TestStringifyValueContentPins(t *testing.T) {
	jrt := newStringifyTestRuntime(t)

	cases := []struct {
		expr string
		want string
	}{
		{`({a: 1, b: "x"})`, `{"a":1,"b":"x"}`},
		{`([1, 2, {c: true}])`, `[1,2,{"c":true}]`},
		{`({nested: {deep: {list: ["x", null]}}})`, `{"nested":{"deep":{"list":["x",null]}}}`},
		// Functions are dropped by JSON.stringify (the F3 contract).
		{`({fn: function () {}, keep: 7})`, `{"keep":7}`},
		{`("just a string")`, `"just a string"`},
	}
	for _, tc := range cases {
		v := evalStashValue(t, jrt, tc.expr)
		got, err := jrt.stringifyValue(v)
		v.Free()
		if err != nil {
			t.Fatalf("stringifyValue(%s): %v", tc.expr, err)
		}
		if got != tc.want {
			t.Fatalf("stringifyValue(%s) = %s, want %s", tc.expr, got, tc.want)
		}
		// And it must be valid JSON for Go's unmarshaler.
		var out any
		if err := json.Unmarshal([]byte(got), &out); err != nil {
			t.Fatalf("stringifyValue(%s) not valid JSON: %v (%s)", tc.expr, err, got)
		}
	}
}

func TestStringifyValueNotSerializable(t *testing.T) {
	jrt := newStringifyTestRuntime(t)

	// Cyclic structure → JSON.stringify throws → helper returns undefined →
	// stringifyValue surfaces an error (not corrupt bytes).
	v := evalStashValue(t, jrt, `(function () { var a = {x: 1}; a.self = a; return a; })()`)
	defer v.Free()
	if _, err := jrt.stringifyValue(v); err == nil {
		t.Fatalf("cyclic value: expected an error, got none")
	}
}

// TestStringifyUnderAllocationChurn is the corruption regression: the old
// Value.JSONStringify() path returned a pointer into freed WASM heap, so any
// interleaved allocation that reused the block corrupted the read. Round-trip
// a representative provider-config shape repeatedly while churning the heap —
// every iteration must match exactly.
func TestStringifyUnderAllocationChurn(t *testing.T) {
	jrt := newStringifyTestRuntime(t)

	const expr = `({
		name: "corporate-ai",
		models: [
			{id: "m1", name: "Model One", contextWindow: 8192, maxTokens: 2048},
			{id: "m2", name: "Model Two", contextWindow: 32768, maxTokens: 8192}
		],
		oauth: {name: "OAuth", usesCallbackServer: false},
		headers: {"X-Flag": "yes"},
		counters: {a: 1, b: 2.5, c: -7}
	})`

	for i := 0; i < 200; i++ {
		v := evalStashValue(t, jrt, expr)
		// Through the REAL registerProvider bridge (jsProviderConfigToGo) —
		// reverting that call site to the binding's JSONStringify corrupts
		// under this churn deterministically enough to kill the mutant.
		cfg, err := jsProviderConfigToGo(jrt, v)
		v.Free()
		if err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
		if cfg.Name != "corporate-ai" || len(cfg.Models) != 2 || cfg.Models[1].ContextWindow != 32768 {
			t.Fatalf("iteration %d wrong decode: %+v", i, cfg)
		}

		// Churn: interleave runtime activity so freed blocks get reused (the
		// old path's corruption trigger).
		churn := evalStashValue(t, jrt, `({pad: "`+strconv.Itoa(i)+`".repeat(64), arr: [1,2,3,4,5,6,7,8]})`)
		s, err := jrt.stringifyValue(churn)
		churn.Free()
		if err != nil || s == "" {
			t.Fatalf("churn %d failed: %v %q", i, err, s)
		}
	}
}

// TestRegisterProviderRealChain is the E1 detonation shape pinned at unit
// tier: a provider-config registration through the real LoadExtensions →
// factory chain (the exact sequence that corrupted in the live binary).
func TestRegisterProviderRealChain(t *testing.T) {
	src := `export default function (pi) {
  pi.registerTool({
    name: "chain_tool",
    label: "Chain Tool",
    description: "d",
    parameters: { type: "object", properties: { target: { type: "string", description: "t" } }, required: ["target"] },
    execute: function (toolCallId, params, signal, onUpdate, ctx) {
      return { content: [{ type: "text", text: "ok" }], details: {} };
    }
  });
  pi.registerProvider("chain-provider", {
    name: "Chain Provider",
    models: [{ id: "chain-model", name: "Chain Model", contextWindow: 8192, maxTokens: 2048 }],
    oauth: {
      name: "Chain OAuth",
      usesCallbackServer: false,
      login: function (callbacks) { return callbacks.onPrompt({ message: "code:" }); }
    }
  });
}`
	dir := t.TempDir()
	p := filepath.Join(dir, "chain-ext.ts")
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	result := LoadExtensions([]string{p}, dir, nil)
	if result.JSRuntime == nil {
		t.Fatal("LoadExtensions produced no JSRuntime")
	}
	jrt := result.JSRuntime.(*JSRuntime)
	defer jrt.Close()
	if len(result.Errors) > 0 {
		for _, e := range result.Errors {
			t.Errorf("load error: %s: %s", e.Path, e.Error)
		}
		return
	}
	if len(result.Runtime.PendingProviderRegistrations) != 1 {
		t.Fatalf("pending provider registrations = %d, want 1", len(result.Runtime.PendingProviderRegistrations))
	}
	reg := result.Runtime.PendingProviderRegistrations[0]
	if reg.Name != "chain-provider" {
		t.Fatalf("provider name = %q", reg.Name)
	}
	h, ok := reg.Config.OAuth.(*JSOAuthHandles)
	if !ok || h.LoginHandle == 0 {
		t.Fatalf("oauth handles not pinned: %+v", reg.Config.OAuth)
	}
	if len(reg.Config.Models) != 1 || reg.Config.Models[0].ID != "chain-model" {
		t.Fatalf("models not bridged: %+v", reg.Config.Models)
	}
	// The tool registered too (its def JSON bridge is on the same fix).
	found := false
	for _, ext := range result.Extensions {
		for _, tl := range ext.Tools {
			if tl.Definition.Name == "chain_tool" {
				found = true
				var props map[string]any
				if err := json.Unmarshal(tl.Definition.Parameters, &props); err != nil {
					t.Fatalf("tool parameters corrupted: %v (%s)", err, string(tl.Definition.Parameters))
				}
				// The fixture has NO promptSnippet — an unguarded read renders
				// JS undefined as the literal "undefined" (the E1 finding).
				if tl.Definition.PromptSnippet != "" {
					t.Fatalf("absent promptSnippet leaked as %q", tl.Definition.PromptSnippet)
				}
			}
		}
	}
	if !found {
		t.Fatalf("chain_tool not registered")
	}
}
