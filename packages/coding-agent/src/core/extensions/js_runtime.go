package extensions

// js_runtime.go owns the qjs (QuickJS-NG/WASM) runtime that executes pi
// extensions. Each JSRuntime is created once per LoadExtensions call and lives
// as long as the extensions do (anchored on LoadExtensionsResult.JSRuntime).
//
// Responsibilities:
//   - Own the *qjs.Runtime / *qjs.Context and free it on Close.
//   - Evaluate a transpiled extension module and return its default export
//     (the factory function).
//   - Store JS-side callables (event handlers, tool execute fns, command/shortcut
//     handlers) as *qjs.Value, pinned so they survive across Go calls.
//   - Invoke those callables from Go, marshaling Go values → JS and the JS
//     return → Go via JSON (the safe, shape-stable bridge across the WASM
//     boundary).

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/fastschema/qjs"
)

// JSRuntime wraps a single qjs runtime/context used to run JS extensions.
type JSRuntime struct {
	mu  sync.Mutex
	rt  *qjs.Runtime
	ctx *qjs.Context

	// cwd is the working directory the extensions were loaded against; it's
	// surfaced to handlers/tools via their ctx objects.
	cwd string

	// holder is a persistent JS object used as a Go-owned function registry:
	// pinCallable stores JS functions here as holder[id] = fn via
	// SetPropertyStr (NOT Eval — Eval re-entrancy from a Go callback deadlocks
	// the qjs runtime). __piFire reads from this same holder.
	holder *qjs.Value

	// poisoned is set when a qjs WASM call panicked (typically after a JS
	// exception left the runtime in an unsafe state). Once poisoned, every
	// operation returns errPoisonedRuntime without touching qjs — the runtime
	// is dead until Close. This prevents a single throwing extension from
	// crashing the host process via the deferred Value.Free() calls that follow.
	poisoned bool
	nextID   int64

	// toolCtx is the late-bound provider for the runner ctx map handed to JS
	// tool/command/shortcut callables. The session wires it in buildRuntime —
	// after the ExtensionRunner exists — mirroring TS's
	// ctxFactory = () => runner.createContext(): the map is resolved at
	// execute time, so later BindCore updates are reflected. nil (pre-bind, or
	// in unit tests that call Definition.Execute directly) falls back to
	// {"cwd": cwd} — the same no-op-default shape TS's runner uses.
	toolCtx func() map[string]any

	// commandCtx is the late-bound provider for the COMMAND-ctx map (TS
	// createCommandContext: the base ctx + the six session-control actions).
	// Only the pi.registerCommand bridge consults it — TS gives command
	// handlers an ExtensionCommandContext while event handlers, tools, and
	// shortcuts get the plain ExtensionContext (types.ts:1066 vs 1079).
	// Wired alongside toolCtx by the session's runtime. nil → toolCtx →
	// {"cwd": cwd}.
	commandCtx func() map[string]any

	// --- F1: deferred action bridge (waitForIdle/newSession/fork/navigateTree/
	// switchSession/reload). The switch actions emit extension events, so they
	// can NEVER run inside the submitting handler's bridge call: qjs forbids
	// Eval re-entrancy (js_runtime.go:124-133) and j.mu is non-reentrant — a
	// nested emit would deadlock on both. Instead the shim returns a native
	// Promise, __piSubmitAction only enqueues, and the dispatcher goroutine
	// executes the request OUTSIDE j.mu (event emits re-enter the runtime via
	// normal lock contention), then settles the promise from a fresh Eval
	// entry (__piCompleteAction; the qjs eval pumps pending jobs across
	// entries — probe-verified 2026-11-25, so `await ctx.newSession()`
	// continuations resume).
	actionQ    []*jsActionRequest
	actionQMu  sync.Mutex
	actionWake chan struct{}
	quit       chan struct{}
	closeOnce  sync.Once

	// actionExec executes one queued action on the dispatcher goroutine.
	// Wired by the session's runtime (the SetToolCtxProvider seam — the
	// executor needs the AgentSessionRuntime/AgentSession, which the
	// extensions package cannot import). nil → every action rejects.
	actionExec func(name string, payload map[string]any, withSessionID int64) (map[string]any, error)

	// lastCompleteErr: the completion eval's error when one fails (normally
	// empty). Kept as a field so tests and diagnostics can surface it — a
	// silently-failing completion would strand the shim promise forever.
	lastCompleteErr string

	// --- F4: live abort signal (ctx.signal) ---
	// One abort state per run ctx (the context returned by Agent.Signal()).
	// Keyed by the ctx VALUE so the ctx.signal facade and the tool-execute
	// arg-3 facade — the same ctx in Go, the same signal object in TS — share
	// one state and one listener set. Entries are tiny and never pruned (one
	// per run with a signal-bearing ctx build; the same magnitude as the F1
	// holder pins — documented negligible). Lock order: j.mu may be held when
	// taking signalStatesMu, never the reverse.
	signalStates     map[context.Context]*jsSignalState
	signalStatesByID map[int64]*jsSignalState
	signalStatesMu   sync.Mutex
	nextSignalID     int64

	// --- F3: bridged oauth calls (the reverse-invocation contract) ---
	// Go fires a pinned JS login/refresh fn inside ONE short fresh Eval (the
	// begin eval runs only the fn's synchronous prefix — its awaits pend as
	// promises), then the runtime goes idle while the Go caller (login
	// dialog) blocks for minutes in its own goroutine. Callback promises
	// (onPrompt/onSelect/onManualCodeInput) are settled via fresh Evals
	// (SettleOAuthWait — the completeAction shape); the final credentials
	// arrive through the fn's promise .then bridging to __piCallDone. The
	// JS thread never parks for the flow's duration.
	pendingOAuthCalls   map[int64]*pendingOAuthCall
	pendingOAuthCallsMu sync.Mutex
	nextOAuthCallID     int64

	// async holds the calls whose promises are still pending and the timers
	// (js_async.go).
	async jsAsyncState
	sends jsSends
}

// jsActionRequest is one deferred ctx-action invocation enqueued by the JS
// shim (ctx.newSession() & friends) and executed by the dispatcher goroutine.
type jsActionRequest struct {
	id            int64
	name          string
	payload       map[string]any // the shim's {arg, opts} JSON, parsed
	withSessionID int64          // pinned JS fn for options.withSession (0 = none)
}

// errPoisonedRuntime is returned by every operation after the qjs runtime
// entered an unrecoverable state (a WASM panic, usually triggered by a JS
// exception poisoning the handle table). Callers should treat it as fatal
// for this JSRuntime and let the load fail; the host process keeps running.
var errPoisonedRuntime = fmt.Errorf("JS runtime is poisoned (a prior operation panicked; the runtime must be closed and recreated)")

// safeCall runs fn against qjs and recovers from any panic. If the panic
// fires, the runtime is marked poisoned and the recovered value is returned
// as part of the error. Caller MUST hold j.mu (all callers do — every public
// method locks first).
func (j *JSRuntime) safeCall(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			j.poisoned = true
			j.failPendingCalls(errPoisonedRuntime)
			err = fmt.Errorf("qjs panic (runtime poisoned): %v", r)
		}
	}()
	return fn()
}

// NewJSRuntime creates a qjs runtime. The returned JSRuntime must be Closed
// when the extensions it owns are discarded.
func NewJSRuntime() (*JSRuntime, error) {
	j := &JSRuntime{}
	var rt *qjs.Runtime
	if err := j.safeCall(func() error {
		var rerr error
		rt, rerr = qjs.New()
		if rerr != nil {
			return fmt.Errorf("create qjs runtime: %w", rerr)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	j.rt = rt
	j.ctx = rt.Context()
	j.actionWake = make(chan struct{}, 1)
	j.quit = make(chan struct{})
	j.startActionDispatcher()
	if err := j.installMinimalShims(); err != nil {
		j.Close()
		return nil, err
	}
	return j, nil
}

// Close releases the qjs runtime. After Close the JSRuntime is unusable.
// The qjs runtime frees ALL values on Close, so we do NOT free individual
// pinned values (that would double-free and panic after a JS exception
// corrupts the handle table). Just reap the runtime. Recover defensively in
// case Close trips on a poisoned runtime.
func (j *JSRuntime) Close() {
	j.closeOnce.Do(func() { close(j.quit) }) // stop the action dispatcher, release awaitCall
	j.stopTimers(false)
	j.abortPendingOAuthCalls("JS runtime closed") // F3: no caller blocks forever on a dead runtime
	j.mu.Lock()
	defer j.mu.Unlock()
	defer func() { _ = recover() }()
	if j.rt != nil {
		j.rt.Close()
		j.rt = nil
		j.ctx = nil
	}
	j.poisoned = false
}

// installMinimalShims provides the few globals that pi extensions expect but
// qjs doesn't ship by default: console.log, and the handler registry + invoker.
//
// CRITICAL re-entrancy constraint: qjs is single-threaded and a Go callback
// fired during an Eval CANNOT itself call Eval (it deadlocks). So the pin
// mechanism is split:
//   - The Go-owned holder object (j.holder) is built once here. Go callbacks
//     store JS functions into it via SetPropertyStr (a non-Eval WASM call,
//     re-entrancy-safe).
//   - __piFire(id, ...args) reads from this same holder by id and invokes.
//   - __piPin(fn) (used by the EvalModule CJS wrapper, called from pure JS
//     during module load, NOT from a Go callback) stores via the holder too
//     so both paths share one registry.
func (j *JSRuntime) installMinimalShims() error {
	c := j.ctx
	setFuncNoLeak(c, "__js_log", func(t *qjs.This) (*qjs.Value, error) {
		args := t.Args()
		parts := make([]string, 0, len(args))
		for _, a := range args {
			parts = append(parts, a.String())
		}
		if jsLogger != nil {
			jsLogger(strings.Join(parts, " "))
		}
		return c.NewUndefined(), nil
	})
	// __piSubmitAction: the enqueue half of the deferred action bridge. Called
	// from the __piMakeAction shims during a handler's Eval (j.mu held) — it
	// must NEVER block or touch qjs beyond reading its args: enqueue + wake.
	setFuncNoLeak(c, "__piSubmitAction", func(t *qjs.This) (*qjs.Value, error) {
		args := t.Args()
		var id int64
		var name, payload string
		var withSessionID int64
		if len(args) > 0 {
			id = int64(args[0].Int32())
		}
		if len(args) > 1 {
			name = args[1].String()
		}
		if len(args) > 2 {
			payload = args[2].String()
		}
		if len(args) > 3 && !args[3].IsNull() && !args[3].IsUndefined() {
			withSessionID = int64(args[3].Int32())
		}
		req := &jsActionRequest{id: id, name: name, withSessionID: withSessionID}
		if payload != "" {
			if err := json.Unmarshal([]byte(payload), &req.payload); err != nil {
				req.payload = nil
			}
		}
		j.enqueueAction(req)
		return c.NewUndefined(), nil
	})
	// __piSignalAborted(id): the live aborted read behind the ctx.signal
	// facade's `get aborted()` accessor (F4). Same contract as
	// __piSubmitAction: never blocks, touches nothing but its args (a
	// mutex-protected map read + a ctx.Err check).
	setFuncNoLeak(c, "__piSignalAborted", func(t *qjs.This) (*qjs.Value, error) {
		args := t.Args()
		var id int64
		if len(args) > 0 {
			id = int64(args[0].Int32())
		}
		return c.NewBool(j.signalAborted(id)), nil
	})
	// __piSignalWatch(id): arm the abort watcher on the first listener
	// registration (idempotent per signal state). Spawns a goroutine — pure
	// Go, no qjs access from inside this callback.
	setFuncNoLeak(c, "__piSignalWatch", func(t *qjs.This) (*qjs.Value, error) {
		args := t.Args()
		var id int64
		if len(args) > 0 {
			id = int64(args[0].Int32())
		}
		j.signalWatch(id)
		return c.NewUndefined(), nil
	})
	// __piLoginNotify(callId, kind, payloadJSON): the JS login fn reporting a
	// flow event (onAuth/onPrompt/onProgress/onSelect/onManualCodeInput) to
	// the Go caller (F3). Same contract as __piSubmitAction: never blocks
	// (buffered channel + non-blocking send), touches nothing but its args.
	setFuncNoLeak(c, "__piLoginNotify", func(t *qjs.This) (*qjs.Value, error) {
		args := t.Args()
		var callID int64
		var kind, payload string
		if len(args) > 0 {
			callID = int64(args[0].Int32())
		}
		if len(args) > 1 {
			kind = args[1].String()
		}
		if len(args) > 2 {
			payload = args[2].String()
		}
		j.notifyOAuthCall(callID, kind, payload)
		return c.NewUndefined(), nil
	})
	// __piCallDone(callId, ok, payloadJSON): the pinned login/refresh fn's
	// promise settled — credentials JSON on ok, an error message otherwise
	// (F3). Delivers once and removes the pending call.
	setFuncNoLeak(c, "__piCallDone", func(t *qjs.This) (*qjs.Value, error) {
		args := t.Args()
		var callID int64
		var ok bool
		var payload string
		if len(args) > 0 {
			callID = int64(args[0].Int32())
		}
		if len(args) > 1 {
			ok = args[1].Bool()
		}
		if len(args) > 2 {
			payload = args[2].String()
		}
		j.finishOAuthCall(callID, ok, payload)
		return c.NewUndefined(), nil
	})
	// Build the Go-owned holder object. We keep a Go reference (j.holder) so
	// pinCallable can SetPropertyStr on it directly without Eval.
	j.holder = c.NewObject()
	g := c.Global()
	setPropertyNoLeak(g, "__piHolder", j.holder)

	_, err := j.ctx.Eval("shims.js", qjs.Code(`(function(){
		var c = { log: __js_log, info: __js_log, warn: __js_log, error: __js_log, debug: __js_log };
		if (typeof globalThis !== "undefined") { globalThis.console = c; }
		// Shared id counter for both __piPin (JS-side) and Go-side pinCallable.
		if (!globalThis.__piNextId) globalThis.__piNextId = 1;
		globalThis.__piPin = function (fn) {
			var id = globalThis.__piNextId++;
			globalThis.__piHolder[id] = fn;
			return id;
		};
		// __piFire(id, argsArray) — takes the handle and a pre-built array of
		// positional args. We avoid fn.apply (qjs v0.0.6 has a WASM OOB bug
		// with .apply in certain eval shapes) by switching on arity, since
		// every call site uses a known fixed arg count (handlers=2, execute=5,
		// commands=2). The switch covers 0-8 args which is more than enough.
		globalThis.__piFire = function (id, argsArray) {
			var fn = globalThis.__piHolder[id];
			if (typeof fn !== "function") return undefined;
			var a = argsArray || [];
			switch (a.length) {
				case 0: return fn();
				case 1: return fn(a[0]);
				case 2: return fn(a[0], a[1]);
				case 3: return fn(a[0], a[1], a[2]);
				case 4: return fn(a[0], a[1], a[2], a[3]);
				case 5: return fn(a[0], a[1], a[2], a[3], a[4]);
				case 6: return fn(a[0], a[1], a[2], a[3], a[4], a[5]);
				case 7: return fn(a[0], a[1], a[2], a[3], a[4], a[5], a[6]);
				case 8: return fn(a[0], a[1], a[2], a[3], a[4], a[5], a[6], a[7]);
				default: return fn.apply(null, a);
			}
		};
		// --- Deferred action bridge (F1) ---
		// The bridge shims live in a SECOND eval below: appending them to
		// this eval triggered a qjs v0.0.6 eval-shape corruption (flag-default
		// property reads silently failed and later allocations OOB'd — same
		// family as the known .apply WASM bug; this binding's eval path is
		// size/shape-sensitive). A separate, small Eval is stable.
	})();`), qjs.TypeGlobal())
	if err != nil {
		return err
	}
	// Action-bridge globals (F1): ctx.newSession() & friends return native
	// Promises that the Go dispatcher settles later via __piCompleteAction (a
	// FRESH Eval entry — the switch actions emit extension events and can
	// never run inside the submitting handler's Eval; qjs forbids
	// re-entrancy). The eval pumps pending jobs across entries, so
	// "await ctx.newSession()" continuations resume (probe-verified
	// 2026-11-25). A separate, small Eval keeps the two bootstrap scripts
	// independent.
	_, err = j.ctx.Eval("actions.js", qjs.Code(`(function(){
		globalThis.__piPendingActions = {};
		globalThis.__piNextActionId = 1;
		globalThis.__piCompleteAction = function (id, ok, resultJSON, errMsg) {
			var p = globalThis.__piPendingActions[id];
			if (!p) return undefined;
			delete globalThis.__piPendingActions[id];
			if (ok) { p.resolve(JSON.parse(resultJSON)); }
			else { p.reject(new Error(errMsg)); }
			return undefined;
		};
		// __piMakeAction(name) → the ctx.xxx function for one action.
		// Args normalize: (optionsObj) | (stringArg) | (stringArg, optsObj).
		// options.withSession (a function) is pinned and passed by handle —
		// functions don't survive JSON.
		globalThis.__piMakeAction = function (name) {
			return function (a, b) {
				var arg = a;
				var opts = b;
				if (a && typeof a === "object" && b === undefined) { opts = a; arg = null; }
				if (arg === undefined) arg = null;
				if (opts === undefined || opts === null) opts = {};
				var withSessionId = null;
				var cleaned = {};
				for (var k in opts) {
					if (k === "withSession" && typeof opts[k] === "function") {
						withSessionId = __piPin(opts[k]);
					} else {
						cleaned[k] = opts[k];
					}
				}
				var payload = JSON.stringify({ arg: arg, opts: cleaned });
				return new Promise(function (resolve, reject) {
					var id = globalThis.__piNextActionId++;
					globalThis.__piPendingActions[id] = { resolve: resolve, reject: reject };
					__piSubmitAction(id, name, payload, withSessionId);
				});
			};
		};
	})();`), qjs.TypeGlobal())
	if err != nil {
		return err
	}
	// Signal-bridge globals (F4): the live ctx.signal facade. The facade must
	// be a JS object with a REAL getter for `aborted` — a SetFunc-backed
	// method would break `if (signal.aborted)` truthiness and vanish from
	// JSON (function props are dropped by JSON.stringify, which would also
	// silently break pi.exec's pre-abort check). So it is built per ctx
	// render by __piMakeSignal(id) — the actionShim pattern (a small Eval at
	// handler time; j.mu held by the caller). Listener identity/once/splice
	// semantics are JS-native (Go has no JS-value identity API); the Go side
	// only answers live aborted reads (__piSignalAborted) and arms the abort
	// watcher (__piSignalWatch, once per signal state). A separate, small
	// Eval keeps the three bootstrap scripts independent (the eval-shape
	// lesson at the shims.js comment above).
	_, err = j.ctx.Eval("signal.js", qjs.Code(`(function(){
		globalThis.__piSignalListeners = {};
		globalThis.__piMakeSignal = function (id) {
			var listeners = globalThis.__piSignalListeners[id];
			if (!listeners) listeners = globalThis.__piSignalListeners[id] = [];
			return {
				__piSignalId: id,
				get aborted() { return globalThis.__piSignalAborted(id) === true; },
				addEventListener: function (type, fn, opts) {
					if (typeof fn !== "function") return undefined;
					listeners.push({ fn: fn, once: !!(opts && opts.once === true) });
					globalThis.__piSignalWatch(id);
					return undefined;
				},
				removeEventListener: function (type, fn) {
					for (var i = 0; i < listeners.length; i++) {
						if (listeners[i].fn === fn) { listeners.splice(i, 1); return; }
					}
					return undefined;
				},
			};
		};
		// __piFireSignal(id): invoke every registered listener (Node dispatch
		// semantics: a throwing listener must not stop the others; once-fired
		// listeners are removed first so a re-entry cannot re-call them).
		// Listeners are invoked with no arguments — the reference examples
		// (ssh.ts/sandbox/subagent) never read the abort event object.
		globalThis.__piFireSignal = function (id) {
			var listeners = globalThis.__piSignalListeners[id];
			if (!listeners) return undefined;
			for (var i = 0; i < listeners.length; ) {
				var l = listeners[i];
				if (l.once) { listeners.splice(i, 1); } else { i++; }
				try { l.fn(); } catch (e) { }
			}
			return undefined;
		};
	})();`), qjs.TypeGlobal())
	if err != nil {
		return err
	}
	// OAuth-bridge globals (F3): the reverse-invocation contract. Go fires a
	// pinned JS login/refresh fn through __piBeginCall inside ONE short Eval
	// (only the fn's synchronous prefix runs — its awaits pend as promises;
	// the eval's completion value is the string "started", NEVER a promise —
	// a promise completion value would make QJS_Eval js_std_await it while
	// j.mu is held, the F2 deadlock). The flow's host waits
	// (onPrompt/onSelect/onManualCodeInput) are plain JS promises registered
	// in __piPendingWaits and settled later from fresh Evals
	// (__piSettleWait — the __piCompleteAction shape; the settle eval's job
	// pump runs the login fn's continuation). The final credentials arrive
	// through the fn's promise .then bridging to __piCallDone (a Go SetFunc).
	// The JS thread never parks for the flow's duration. A separate, small
	// Eval keeps the four bootstrap scripts independent.
	_, err = j.ctx.Eval("oauth.js", qjs.Code(`(function(){
		globalThis.__piPendingWaits = {};
		globalThis.__piMakeLoginCallbacks = function (callId) {
			return {
				signal: globalThis.__oauth_signal,
				onAuth: function (info) {
					globalThis.__piLoginNotify(callId, "auth", JSON.stringify(info || {}));
					return undefined;
				},
				onProgress: function (message) {
					globalThis.__piLoginNotify(callId, "progress", JSON.stringify({ message: String(message) }));
					return undefined;
				},
				onPrompt: function (prompt) {
					return new Promise(function (resolve, reject) {
						globalThis.__piPendingWaits[callId].push({ kind: "prompt", resolve: resolve, reject: reject });
						globalThis.__piLoginNotify(callId, "prompt", JSON.stringify(prompt || {}));
					});
				},
				onSelect: function (prompt) {
					return new Promise(function (resolve, reject) {
						globalThis.__piPendingWaits[callId].push({ kind: "select", resolve: resolve, reject: reject });
						globalThis.__piLoginNotify(callId, "select", JSON.stringify(prompt || {}));
					});
				},
				onManualCodeInput: function () {
					return new Promise(function (resolve, reject) {
						globalThis.__piPendingWaits[callId].push({ kind: "manual", resolve: resolve, reject: reject });
						globalThis.__piLoginNotify(callId, "manual", JSON.stringify({}));
					});
				},
			};
		};
		// __piBeginCall(callId, handle, credJSONOrNull): fire the pinned fn.
		// login(callbacks) or refreshToken(cred) — the sync prefix runs here;
		// the returned promise's .then bridges the eventual settlement to
		// __piCallDone. The .then microjobs pump during this eval's drain
		// (already-resolved results) or during the settle evals.
		globalThis.__piBeginCall = function (callId, handle, credJSON) {
			globalThis.__piPendingWaits[callId] = [];
			var fn = globalThis.__piHolder[handle];
			if (typeof fn !== "function") {
				delete globalThis.__piPendingWaits[callId];
				globalThis.__piCallDone(callId, false, "oauth fn for call " + callId + " is not a function (handle " + handle + ")");
				return "started";
			}
			var p;
			if (credJSON === null || credJSON === undefined) {
				p = fn(globalThis.__piMakeLoginCallbacks(callId));
			} else {
				p = fn(JSON.parse(credJSON));
			}
			p.then(function (result) {
					globalThis.__piCallDone(callId, true, JSON.stringify(result === undefined ? null : result));
				}, function (err) {
					globalThis.__piCallDone(callId, false, err && err.message ? err.message : String(err));
				});
			return "started";
		};
		// __piSettleWait(callId, ok, value): FIFO — the Go dialog handles
		// one prompt at a time (the TS dialog serializes identically). Every
		// wait resolves a plain STRING (the typed answer / pasted URL /
		// option id — TS onPrompt/onManualCodeInput/onSelect all resolve
		// strings), so no JSON parsing here: value arrives as the decoded
		// JS string and rejection carries it as the error message. The
		// resolution schedules the login fn's continuation as a microjob;
		// this eval's drain runs it.
		globalThis.__piSettleWait = function (callId, ok, value) {
			var waits = globalThis.__piPendingWaits[callId];
			if (!waits || waits.length === 0) return undefined;
			var w = waits.shift();
			if (ok) { w.resolve(value); }
			else { w.reject(new Error(value)); }
			return undefined;
		};
	})();`), qjs.TypeGlobal())
	if err != nil {
		return err
	}
	// stringify.js — the SAFE JSON-serialization helper (5th bootstrap eval,
	// keeping the scripts independent per the eval-shape lesson above).
	// fastschema/qjs v0.0.6's Value.JSONStringify() is UNUSABLE: its C helper
	// (QJS_JSONStringify, helpers.c:583-608) frees the C string and THEN
	// returns the pointer to it — every read is a use-after-free whose prefix
	// bytes are freelist bookkeeping by the time Go reads them (the
	// "invalid character '\x02'" corruption class; very likely the deep
	// mechanism behind the F1-era silently-wrong flag-default reads via
	// jsValueToGo). Go reaches JSON.stringify through THIS JS function via
	// Value.InvokeJS (the QJS_Call machinery — no Eval, safe inside SetFunc
	// callbacks) and reads the result with String() (the QJS_ToCString path,
	// which does NOT free before read). Found by the E1 live-binary e2e
	// (the in-process F3 fixtures never hit the corrupted heap state).
	_, err = j.ctx.Eval("stringify.js", qjs.Code(`(function(){
		globalThis.__piJSONStringify = function (v) {
			try { return JSON.stringify(v); } catch (e) { return undefined; }
		};
	})();`), qjs.TypeGlobal())
	if err != nil {
		return err
	}
	return j.installAsyncShims()
}

// jsLogger is the optional Go-side sink for console.* output from extensions.
var jsLogger func(msg string)

// SetJSLogger installs a sink for console.log/info/warn/error from extensions.
func SetJSLogger(fn func(msg string)) { jsLogger = fn }

// pinCallable pins a JS function value in the JS-side registry via __piPin
// and returns the id Go uses to reference it. The function survives until
// Close (the registry lives for the runtime's lifetime). Caller holds nothing.
// pinCallable stores a JS function value in the Go-owned holder under a fresh
// id and returns the id. Go callbacks (fired from inside InvokeFactory's Eval,
// which already holds j.mu) invoke this when an extension registers a
// handler/tool/command.
//
// CRITICAL: this method assumes the caller already holds j.mu — it does NOT
// lock (locking would self-deadlock, since InvokeFactory holds the lock while
// the factory's Eval fires these callbacks). The id returned is what
// CallHandler/CallToolExecute/etc. use to fire the function later via __piFire.
//
// Uses SetPropertyStr (non-Eval) only — Eval re-entrancy from a Go callback
// deadlocks qjs, so this path MUST NOT call Eval.
func (j *JSRuntime) pinCallable(fn *qjs.Value) (int64, error) {
	if j.rt == nil {
		return 0, fmt.Errorf("JSRuntime closed")
	}
	if j.poisoned {
		return 0, errPoisonedRuntime
	}
	var id int64
	if err := j.safeCall(func() error {
		// Read-and-increment the JS-side counter via GetPropertyStr/String.
		g := j.ctx.Global()
		cur := g.GetPropertyStr("__piNextId")
		curStr := cur.String()
		cur.Free()
		var curInt int64
		_, _ = fmt.Sscanf(curStr, "%d", &curInt)
		if curInt <= 0 {
			curInt = 1 // first pin
		}
		id = curInt
		// Write the incremented counter back.
		nextVal := j.ctx.NewInt64(curInt + 1)
		setPropertyNoLeak(g, "__piNextId", nextVal)
		nextVal.Free()
		// Store fn in the holder under its id key.
		setPropertyNoLeak(j.holder, fmt.Sprintf("%d", id), fn)
		return nil
	}); err != nil {
		return 0, fmt.Errorf("pin callable: %w", err)
	}
	j.nextID = id
	return id, nil
}

// EvalModule evaluates a (transpiled, CJS) extension module and returns the
// factory function (its default export) as a pinned callable handle.
//
// The CJS source is wrapped so its `module.exports.default` (or just
// `module.exports` if it's a function) is extracted, then pinned via __piPin.
func (j *JSRuntime) EvalModule(absPath string, js []byte) (factoryHandle int64, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.rt == nil {
		return 0, fmt.Errorf("JSRuntime closed")
	}
	if j.poisoned {
		return 0, errPoisonedRuntime
	}
	// CJS shim: provide module/exports, run the source, pin the default export.
	// __piPin returns the id, which becomes this function's return value.
	wrapped := fmt.Sprintf(`(function(){
		var module = { exports: {} };
		var exports = module.exports;
		%s
		var fn = (module.exports && typeof module.exports.default === "function")
			? module.exports.default
			: (typeof module.exports === "function" ? module.exports : null);
		if (typeof fn !== "function") return -1;
		return __piPin(fn);
	})()`, string(js))

	var v *qjs.Value
	if err := j.safeCall(func() error {
		var evalErr error
		v, evalErr = j.ctx.Eval(filepath_base(absPath), qjs.Code(wrapped), qjs.TypeGlobal())
		return evalErr
	}); err != nil {
		return 0, fmt.Errorf("eval %s: %w", absPath, err)
	}
	if v == nil {
		return 0, fmt.Errorf("extension %s: no result", absPath)
	}
	var handle int64
	if err := j.safeCall(func() error {
		handle = int64(v.Int32())
		v.Free()
		return nil
	}); err != nil {
		return 0, fmt.Errorf("eval %s: %w", absPath, err)
	}
	if handle < 0 {
		return 0, fmt.Errorf("extension %s: default export is not a function", absPath)
	}
	j.nextID = handle
	return handle, nil
}

// InvokeFactory calls the pinned factory function, passing it a JS `pi` object
// (built by js_api.go). An async factory is awaited, so everything it registers
// is in place when this returns.
func (j *JSRuntime) InvokeFactory(factoryHandle int64, piValue *qjs.Value) error {
	j.mu.Lock()
	if j.rt == nil {
		j.mu.Unlock()
		return errJSRuntimeClosed
	}
	if j.poisoned {
		j.mu.Unlock()
		return errPoisonedRuntime
	}
	g := j.ctx.Global()
	setPropertyNoLeak(g, "__pi", piValue) // consumes piValue's ref
	call, _, err := j.startCall(factoryHandle, `[globalThis.__pi]`)
	if !j.poisoned {
		setPropertyNoLeak(g, "__pi", j.ctx.NewUndefined())
	}
	j.mu.Unlock()
	if call != nil {
		_, err = j.awaitCall(context.Background(), call)
	}
	if err != nil {
		return fmt.Errorf("invoke factory: %w", err)
	}
	return nil
}

// stringifyValue converts a JS value to its JSON string via the bootstrap
// __piJSONStringify helper (stringify.js) invoked through Value.InvokeJS (the
// QJS_Call machinery — no Eval, so it is safe inside the SetFunc callbacks
// that run while the factory/handler eval holds j.mu) and the SAFE String()
// read. NEVER use the binding's Value.JSONStringify() — it reads freed WASM
// heap (see the stringify.js bootstrap comment for the mechanism). Caller
// holds j.mu and must not Free v (borrowed). A non-serializable value
// (stringify threw → the helper returns undefined) surfaces as an error,
// mirroring the old error surface.
func (j *JSRuntime) stringifyValue(v *qjs.Value) (string, error) {
	if v == nil {
		return "", fmt.Errorf("stringify: nil value")
	}
	g := j.ctx.Global()
	res, err := g.InvokeJS("__piJSONStringify", v)
	if err != nil {
		return "", fmt.Errorf("stringify: %w", err)
	}
	defer res.Free()
	if res.IsUndefined() || res.IsNull() {
		return "", fmt.Errorf("value is not JSON-serializable")
	}
	return res.String(), nil
}

// fireJSON invokes a pinned SYNCHRONOUS callable, passing the args as a JSON
// array which the JS side spreads into positional arguments. Returns the raw JS
// return as Go any (via JSON round-trip), or nil if the callable returned
// undefined. A promise is not awaited (it would stringify to {}): callables
// that may be async go through startCall/awaitCall (js_async.go). Caller holds
// j.mu.
func (j *JSRuntime) fireJSON(handle int64, argsJSON string) (any, error) {
	if j.poisoned {
		return nil, errPoisonedRuntime
	}
	// Parse the args JSON onto globalThis.__fireArgs, then call
	// __piFire(handle, __fireArgs) and JSON.stringify the return. Stashing
	// args on a global avoids building a variadic .apply expression inline
	// (qjs v0.0.6 has a WASM OOB bug with fn.apply across eval boundaries).
	expr := fmt.Sprintf(`(function(){
		globalThis.__fireArgs = %s;
		var ret = __piFire(%d, globalThis.__fireArgs);
		globalThis.__fireArgs = undefined;
		return JSON.stringify(ret);
	})()`, argsJSON, handle)
	var v *qjs.Value
	var evalErr error
	if err := j.safeCall(func() error {
		v, evalErr = j.ctx.Eval("fire.js", qjs.Code(expr), qjs.TypeGlobal())
		return evalErr
	}); err != nil {
		return nil, fmt.Errorf("fire: %w", err)
	}
	if v == nil {
		return nil, nil
	}
	// All subsequent v.* calls happen under safeCall so a poisoned runtime
	// can't crash us during result extraction.
	var isError bool
	var s string
	if err := j.safeCall(func() error {
		defer func() { _ = recover() }() // belt-and-suspenders for v.Free
		isError = v.IsError()
		if isError {
			s = v.String()
		} else {
			s = v.String()
		}
		v.Free()
		return nil
	}); err != nil {
		return nil, fmt.Errorf("fire: %w", err)
	}
	if isError {
		if s == "" {
			s = "JS handler threw"
		}
		return nil, fmt.Errorf("%s", s)
	}
	if s == "undefined" || s == "" {
		return nil, nil
	}
	var out any
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return s, nil // fall back to the raw string
	}
	return out, nil
}

// CallHandler invokes a pinned JS handler with (eventObj, ctxObj) — the two
// positional args every pi event handler receives. The JS handler may return
// a result object (e.g. `{block: true}` for tool_call) or void/undefined.
// The return is marshaled to `any` via JSON.
func (j *JSRuntime) CallHandler(handlerHandle int64, eventObj, ctxObj any) (any, error) {
	args, err := json.Marshal([]any{jsEvent(eventObj), ctxObj})
	if err != nil {
		return nil, fmt.Errorf("marshal handler args: %w", err)
	}
	j.mu.Lock()
	if j.rt == nil {
		j.mu.Unlock()
		return nil, errJSRuntimeClosed
	}
	call, out, err := j.startCall(handlerHandle, string(args))
	j.mu.Unlock()
	if call != nil {
		return j.awaitCall(context.Background(), call)
	}
	return out, err
}

// CallHandlerWithJSCtx is like CallHandler but takes a pre-built JS *qjs.Value
// for the ctx argument (the event is still JSON-marshaled). Used by js_api.go
// when the ctx needs to carry callable JS methods (e.g. ctx.ui.notify) that
// can't survive a JSON round-trip.
//
// OWNERSHIP (story 42): this method CONSUMES ctxValue — qjs SetPropertyStr
// takes the value's reference, so freeing the Go wrapper afterward is a
// double-free that corrupts the WASM heap (verified: it OOBs the next
// allocation). The caller must NOT SafeFree ctxValue after handing it here.
//
// A returned promise is awaited until it settles, ctx is cancelled or the
// runtime closes. Caller holds nothing — this method locks j.mu, and releases
// it while it waits.
func (j *JSRuntime) CallHandlerWithJSCtx(ctx context.Context, handlerHandle int64, eventObj any, ctxValue *qjs.Value) (any, error) {
	eventJSON, err := json.Marshal(jsEvent(eventObj))
	if err != nil {
		j.SafeFree(ctxValue)
		return nil, fmt.Errorf("marshal event: %w", err)
	}
	call, out, err := j.startWithJSCtx(handlerHandle, fmt.Sprintf(`[%s, globalThis.__jscall_ctx]`, eventJSON), ctxValue, nil, nil)
	if call != nil {
		return j.awaitCall(ctx, call)
	}
	return out, err
}

// startWithJSCtx starts a callable whose argument expression refers to live JS
// values: ctxValue as globalThis.__jscall_ctx and, when non-nil, signalValue as
// globalThis.__jscall_signal (NOT bare identifiers — qjs doesn't reliably
// resolve those when they were set via SetPropertyStr; globalThis.X always
// works). Consumes both references. onStarted, when set, runs with j.mu still
// held for a call that is left pending. Locks j.mu.
func (j *JSRuntime) startWithJSCtx(handle int64, argsExpr string, ctxValue, signalValue *qjs.Value, onStarted func(*jsCall)) (*jsCall, any, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.rt == nil {
		return nil, nil, errJSRuntimeClosed // Close reaped the values
	}
	if j.poisoned {
		return nil, nil, errPoisonedRuntime
	}
	g := j.ctx.Global()
	setPropertyNoLeak(g, "__jscall_ctx", ctxValue)
	if signalValue != nil {
		setPropertyNoLeak(g, "__jscall_signal", signalValue)
	}
	call, out, err := j.startCall(handle, argsExpr)
	if j.poisoned {
		return nil, nil, err
	}
	// Release the references the properties held; the callable has its own.
	setPropertyNoLeak(g, "__jscall_ctx", j.ctx.NewUndefined())
	if signalValue != nil {
		setPropertyNoLeak(g, "__jscall_signal", j.ctx.NewUndefined())
	}
	if call != nil && onStarted != nil {
		onStarted(call)
	}
	return call, out, err
}

// SetToolCtxProvider wires the late-bound runner-ctx provider used by the JS
// tool/command/shortcut bridges. Called once by the session's buildRuntime,
// after the ExtensionRunner exists. A nil fn restores the {"cwd"} fallback.
func (j *JSRuntime) SetToolCtxProvider(fn func() map[string]any) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.toolCtx = fn
}

// SetCommandCtxProvider wires the late-bound COMMAND-ctx provider (TS
// createCommandContext: base ctx + the six session-control actions). Only the
// pi.registerCommand bridge consults it. Called by the session's runtime; nil
// falls back to the tool provider, then {"cwd"}.
func (j *JSRuntime) SetCommandCtxProvider(fn func() map[string]any) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.commandCtx = fn
}

// commandCtxMap resolves the command ctx at call time with the same
// stale-panic recovery as runnerCtxMap.
func (j *JSRuntime) commandCtxMap() (runnerCtx map[string]any) {
	j.mu.Lock()
	fn := j.commandCtx
	j.mu.Unlock()
	if fn == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			runnerCtx = nil
		}
	}()
	return fn()
}

// ctxProviderChain returns the effective ctx map for the command bridge:
// command provider → tool provider → nil (caller applies the {"cwd"} fallback).
func (j *JSRuntime) ctxProviderChain() map[string]any {
	if m := j.commandCtxMap(); m != nil {
		return m
	}
	return j.runnerCtxMap()
}

// actionShim returns a fresh JS function value implementing the named
// deferred action (ctx.newSession() & friends) via the __piMakeAction factory.
// The returned value holds one reference — the caller consumes it via
// SetPropertyStr (the story-42 ownership contract) and must NOT free it.
// Caller holds j.mu (BuildJSContext takes it).
func (j *JSRuntime) actionShim(name string) *qjs.Value {
	if j.rt == nil || j.poisoned {
		return nil
	}
	var v *qjs.Value
	_ = j.safeCall(func() error {
		var err error
		v, err = j.ctx.Eval("mkaction.js", qjs.Code(fmt.Sprintf(`__piMakeAction(%s)`, mustJSONString(name))), qjs.TypeGlobal())
		return err
	})
	if j.poisoned || v == nil {
		return nil // a poisoned runtime's value is dead; Close reaps it
	}
	return v
}

// SetActionExecutor wires the deferred-action executor (the dispatcher's
// backend). The executor runs OUTSIDE j.mu on the dispatcher goroutine: it
// may block (waitForIdle), emit extension events (session switches — the
// emits re-enter the runtime via normal j.mu contention), and must recover
// its own stale-session panics defensively (dispatchOne also recovers).
// Returns the action result (marshaled to the promise) and any error.
func (j *JSRuntime) SetActionExecutor(fn func(name string, payload map[string]any, withSessionID int64) (map[string]any, error)) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.actionExec = fn
}

// getActionExecutor reads the executor under j.mu.
func (j *JSRuntime) getActionExecutor() func(name string, payload map[string]any, withSessionID int64) (map[string]any, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.actionExec
}

// enqueueAction appends a request and wakes the dispatcher. Safe to call from
// inside a qjs Go-callback (never blocks on j.mu — it only takes actionQMu).
func (j *JSRuntime) enqueueAction(req *jsActionRequest) {
	j.actionQMu.Lock()
	j.actionQ = append(j.actionQ, req)
	j.actionQMu.Unlock()
	select {
	case j.actionWake <- struct{}{}:
	default:
	}
}

// popAction dequeues the next request, or ok=false when the queue is empty.
func (j *JSRuntime) popAction() (*jsActionRequest, bool) {
	j.actionQMu.Lock()
	defer j.actionQMu.Unlock()
	if len(j.actionQ) == 0 {
		return nil, false
	}
	req := j.actionQ[0]
	j.actionQ[0] = nil
	j.actionQ = j.actionQ[1:]
	return req, true
}

// startActionDispatcher launches the goroutine that executes queued ctx
// actions. One request at a time (handlers are sequential by design, and two
// concurrent session switches would race the runtime teardown). Exits when
// Close closes j.quit; pending requests are then abandoned.
func (j *JSRuntime) startActionDispatcher() {
	go func() {
		for {
			select {
			case <-j.quit:
				return
			case <-j.actionWake:
			}
			for {
				req, ok := j.popAction()
				if !ok {
					break
				}
				if !j.dispatchAction(req) {
					return
				}
			}
		}
	}()
}

// dispatchAction executes one queued action and settles its promise.
// Returns false when the runtime is dead (closed/poisoned) so the dispatcher
// goroutine can exit.
func (j *JSRuntime) dispatchAction(req *jsActionRequest) bool {
	if j.isDead() {
		return false
	}
	exec := j.getActionExecutor()
	var result map[string]any
	var execErr error
	if exec == nil {
		execErr = fmt.Errorf("no action executor is wired for this JS runtime")
	} else {
		// Run OUTSIDE j.mu. A stale-session panic here must not kill the
		// dispatcher goroutine — recover into a rejection.
		func() {
			defer func() {
				if r := recover(); r != nil {
					execErr = fmt.Errorf("action %s panicked: %v", req.name, r)
				}
			}()
			result, execErr = exec(req.name, req.payload, req.withSessionID)
		}()
	}
	if j.isDead() {
		return false
	}
	j.completeAction(req.id, execErr == nil, result, errMsgForAction(execErr))
	return true
}

// completeAction settles the shim promise from a FRESH Eval entry (holds
// j.mu). The resolve schedules the await continuation as a pending job; the
// eval's job pump resumes it (probe-verified). A missing pending id (runtime
// closed before completion, or the promise dropped) is a no-op.
func (j *JSRuntime) completeAction(id int64, ok bool, result map[string]any, errMsg string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.lastCompleteErr = "entered"
	if j.rt == nil || j.poisoned {
		j.lastCompleteErr = "dead-runtime"
		return
	}
	resJSON := "null" // JS literal: JSON.parse(null) → null
	if ok && result != nil {
		if b, err := json.Marshal(result); err == nil {
			// The JS side does JSON.parse(resultJSON) — the result must cross
			// as a QUOTED string literal, not an inline object literal (which
			// would arrive as an object and stringify to "[object Object]").
			resJSON = mustJSONString(string(b))
		}
	}
	expr := fmt.Sprintf(`globalThis.__piCompleteAction(%d, %v, %s, %s); "done";`, id, ok, resJSON, mustJSONString(errMsg))
	if cErr := j.safeCall(func() error {
		v, err := j.ctx.Eval("action.js", qjs.Code(expr), qjs.TypeGlobal())
		if v != nil {
			v.Free()
		}
		return err
	}); cErr != nil {
		// A failed completion strands the shim promise forever — the error is
		// kept on the runtime (lastCompleteErr) rather than swallowed.
		j.lastCompleteErr = cErr.Error()
	}
}

// errMsgForAction renders an executor error for the promise rejection.
func errMsgForAction(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// isDead reports closed-or-poisoned without locking j.mu from the dispatcher
// (a plain read; Close's rt=nil write is ordered by the j.mu handoff in the
// worst case and this is only a liveness hint).
func (j *JSRuntime) isDead() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.rt == nil || j.poisoned
}

// --- F4: live abort signal state ---

// jsSignalState is the Go-side abort source for one run: the context returned
// by Agent.Signal(). That ctx is cancelled ONLY by Abort() (runWithLifecycle
// never cancels on natural completion), so ctx.Err() != nil is exactly TS's
// signal.aborted — false forever on natural completion (TS's discarded
// controller), true the moment the run aborts.
type jsSignalState struct {
	id        int64
	ctx       context.Context
	watchOnce sync.Once
}

// signalStateFor returns (creating on first use) the abort state for sig.
// Takes only signalStatesMu — safe from a Go callback and from buildJSSignal
// (which holds j.mu; lock order j.mu → signalStatesMu, never reversed).
func (j *JSRuntime) signalStateFor(sig context.Context) *jsSignalState {
	j.signalStatesMu.Lock()
	defer j.signalStatesMu.Unlock()
	if st, ok := j.signalStates[sig]; ok {
		return st
	}
	if j.signalStates == nil {
		j.signalStates = make(map[context.Context]*jsSignalState)
		j.signalStatesByID = make(map[int64]*jsSignalState)
	}
	j.nextSignalID++
	st := &jsSignalState{id: j.nextSignalID, ctx: sig}
	j.signalStates[sig] = st
	j.signalStatesByID[st.id] = st
	return st
}

// signalAborted reports the live abort read behind the facade's getter.
// Unknown ids read false (only reachable for a hand-built id — facades always
// come from buildJSSignal, which registers the state first).
func (j *JSRuntime) signalAborted(id int64) bool {
	j.signalStatesMu.Lock()
	st := j.signalStatesByID[id]
	j.signalStatesMu.Unlock()
	if st == nil {
		return false
	}
	return st.ctx.Err() != nil
}

// signalStateByID resolves the abort state behind a facade's __piSignalId
// marker (pi.exec's options path). nil for unknown ids.
func (j *JSRuntime) signalStateByID(id int64) *jsSignalState {
	j.signalStatesMu.Lock()
	defer j.signalStatesMu.Unlock()
	return j.signalStatesByID[id]
}

// signalWatch arms the abort watcher exactly once per state (addEventListener
// calls it on every registration; the watcher is idempotent). If the signal
// is ALREADY aborted the watcher is not started — Node fires no retroactive
// abort events for listeners added after the fact (check signal.aborted
// first, as the reference examples do).
func (j *JSRuntime) signalWatch(id int64) {
	j.signalStatesMu.Lock()
	st := j.signalStatesByID[id]
	j.signalStatesMu.Unlock()
	if st == nil || st.ctx.Err() != nil {
		return
	}
	st.watchOnce.Do(func() { go j.watchSignal(st) })
}

// watchSignal waits for the run's abort and fires the JS-side listeners from
// a fresh Eval entry — the completeAction shape (qjs forbids re-entrancy, so
// the fire can never run inside the handler Eval that registered the
// listener; it waits on j.mu and runs when the runtime is next free). Fire
// latency is therefore the next runtime entry (~immediate when the runtime
// is idle, after the current eval when it is parked) — TS dispatches
// synchronously on abort; documented divergence. A run that ends naturally
// never cancels its ctx, so the watcher parks until Close (quit) — one tiny
// goroutine per listener-arming run, documented negligible.
func (j *JSRuntime) watchSignal(st *jsSignalState) {
	select {
	case <-st.ctx.Done():
	case <-j.quit:
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.rt == nil || j.poisoned {
		return
	}
	expr := fmt.Sprintf(`globalThis.__piFireSignal(%d); "fired";`, st.id)
	_ = j.safeCall(func() error {
		v, err := j.ctx.Eval("fire-signal.js", qjs.Code(expr), qjs.TypeGlobal())
		if v != nil {
			v.Free()
		}
		return err
	})
}

// DispatchPendingActions drains every queued ctx action synchronously (each
// one executed + settled). Production uses the dispatcher goroutine; tests
// call this for determinism instead of racing goroutine scheduling.
func (j *JSRuntime) DispatchPendingActions() {
	for {
		req, ok := j.popAction()
		if !ok {
			return
		}
		if !j.dispatchAction(req) {
			return
		}
	}
}

// runnerCtxMap resolves the runner ctx at call time (TS createContext's
// late-binding), or nil when no provider is wired. The provider is invoked
// outside any qjs call, so a stale-runner panic (CreateContext asserts active)
// is recovered into nil → the caller falls back to {"cwd"}.
func (j *JSRuntime) runnerCtxMap() (runnerCtx map[string]any) {
	j.mu.Lock()
	fn := j.toolCtx
	j.mu.Unlock()
	if fn == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			runnerCtx = nil
		}
	}()
	return fn()
}

// CallToolExecuteWithJSCtx is the ctx-rich form of the tool-execute invoke: it
// passes (toolCallId, params, signal, null, ctx) with the ctx as a pre-built
// JS value (toolCallId/params still cross as JSON). Mirrors
// CallHandlerWithJSCtx; used by the JS tool bridge so execute's 5th argument
// carries the full runner ctx (cwd/model/isIdle/ui/...), which can't survive a
// JSON round-trip.
//
// signalObj is the F4 live AbortSignal facade (*qjs.Value — stashed on
// globalThis.__jscall_signal and referenced inline, exactly like __jscall_ctx)
// or plain JSON data (the story-42 {aborted} snapshot path; unit tests and
// no-run executes).
//
// OWNERSHIP: CONSUMES ctxValue AND a *qjs.Value signalObj (qjs SetPropertyStr
// takes the value's reference — freeing it afterward is a double-free that
// corrupts the WASM heap). On a dead/poisoned runtime the values are left to
// Close's reap.
//
// A returned promise is awaited until it settles or ctx (the run's) is
// cancelled, with j.mu released meanwhile. On cancellation the call returns
// ctx's error at once; the tool's own abort listeners still fire, and whatever
// it settles to afterwards is dropped.
func (j *JSRuntime) CallToolExecuteWithJSCtx(ctx context.Context, executeHandle int64, toolCallID string, params, signalObj any, ctxValue *qjs.Value) (any, error) {
	// Flat 5-element args array: the head pieces marshal individually and the
	// live values (ctx, signal facade) ride as globalThis references (NOT
	// nested — a marshaled []any{toolCallID, params, signal, nil} would arrive
	// as ONE array arg). Marshal before stashing so a failure leaves us
	// owning ctxValue.
	idJSON, errID := json.Marshal(toolCallID)
	paramsJSON, errParams := json.Marshal(params)
	signalValue, isValue := signalObj.(*qjs.Value)
	signalJSON := "null"
	var errSignal error
	if isValue {
		signalJSON = "globalThis.__jscall_signal" // inline reference; stashed by startWithJSCtx
	} else {
		var sb []byte
		sb, errSignal = json.Marshal(signalObj)
		if errSignal == nil && len(sb) > 0 {
			signalJSON = string(sb)
		}
	}
	if errID != nil || errParams != nil || errSignal != nil {
		j.SafeFree(ctxValue)
		j.SafeFree(signalValue)
		return nil, fmt.Errorf("marshal tool args: %v/%v/%v", errID, errParams, errSignal)
	}
	argsJSON := fmt.Sprintf(`[%s, %s, %s, null, globalThis.__jscall_ctx]`, idJSON, paramsJSON, signalJSON)
	call, out, err := j.startWithJSCtx(executeHandle, argsJSON, ctxValue, signalValue, nil)
	if call != nil {
		return j.awaitCall(ctx, call)
	}
	return out, err
}

// CallCommandHandlerWithJSCtx is the ctx-rich form of the command invoke:
// (args, ctx) with the ctx as a pre-built JS value (TS command handlers get
// the ExtensionCommandContext shape).
//
// An async handler is NOT awaited past its first real wait: `await
// ctx.waitForIdle()` or `await ctx.newSession()` would hold up the prompt that
// ran the command, or outlive this session. onLate (may be nil) receives the
// error if such a handler rejects after this method has returned.
//
// OWNERSHIP: CONSUMES ctxValue (see CallToolExecuteWithJSCtx).
func (j *JSRuntime) CallCommandHandlerWithJSCtx(handlerHandle int64, args string, ctxValue *qjs.Value, onLate func(error)) error {
	jsArgs := fmt.Sprintf(`[%s, globalThis.__jscall_ctx]`, mustJSONString(args))
	_, _, err := j.startWithJSCtx(handlerHandle, jsArgs, ctxValue, nil, func(call *jsCall) { j.detachCall(call, onLate) })
	return err
}

// mustJSONString marshals v to a JSON string literal; on failure returns the
// quoted raw value (args here is a plain string, so this can't realistically
// fail — kept total for safety).
func mustJSONString(v string) string {
	b, err := json.Marshal(v)
	if err != nil {
		return `"` + v + `"`
	}
	return string(b)
}

// CallShortcutHandler invokes a pinned JS shortcut handler with (ctx) — the
// single ExtensionContext argument of the reference signature (types.ts:1146:
// "handler: (ctx: ExtensionContext) => ..."; the old Go bridge passed a
// {"cwd"} event and a null ctx). Async handlers behave as for commands.
//
// OWNERSHIP: CONSUMES ctxValue (see CallToolExecuteWithJSCtx).
func (j *JSRuntime) CallShortcutHandler(handlerHandle int64, ctxValue *qjs.Value, onLate func(error)) error {
	_, _, err := j.startWithJSCtx(handlerHandle, `[globalThis.__jscall_ctx]`, ctxValue, nil, func(call *jsCall) { j.detachCall(call, onLate) })
	return err
}

// NewObject builds an empty JS object on this runtime's context. Used by
// js_api.go to build the `pi` object and its methods.
func (j *JSRuntime) NewObject() *qjs.Value {
	return j.ctx.NewObject()
}

// SafeFree releases a qjs Value, recovering from any panic. Callers that hold
// raw *qjs.Value across operations that can poison the runtime (factory
// invocation, handler dispatch) MUST free those values via SafeFree rather
// than v.Free() directly — otherwise a poisoned runtime will crash the host
// on the deferred free. SafeFree is a no-op on a poisoned runtime.
func (j *JSRuntime) SafeFree(v *qjs.Value) {
	if v == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.poisoned || j.rt == nil {
		return // runtime is dead; values were reaped by qjs already
	}
	_ = j.safeCall(func() error { v.Free(); return nil })
}

// Context exposes the underlying *qjs.Context for js_api.go to install
// Go-backed functions on the global `pi` object.
func (j *JSRuntime) Context() *qjs.Context {
	return j.ctx
}

// IsPoisoned reports whether the runtime has entered the unrecoverable state
// (a WASM panic from a JS exception). Once true, the JSRuntime must be Closed
// and recreated; no operations will succeed.
func (j *JSRuntime) IsPoisoned() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.poisoned
}

// SetCWD records the working directory the extensions were loaded against, so
// handlers/tools receive it via their ctx. Called once by the loader before
// any factory is invoked.
func (j *JSRuntime) SetCWD(cwd string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.cwd = cwd
}

// cwdLabel returns the working directory, read-locked.
func (j *JSRuntime) cwdLabel() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.cwd
}

// filepath_base is filepath.Base without importing path/filepath (kept out to
// avoid an extra import in this file). The qjs Eval uses it only as a label.
func filepath_base(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	if i := strings.LastIndexByte(p, '\\'); i >= 0 {
		return p[i+1:]
	}
	return p
}
