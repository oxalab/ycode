# Feature roadmap — the post-audit plan of action

The port-divergence audit (docs/port-divergence-audit.md) is CLOSED: 42 stories, 34/34
findings, the P9–P16 backlog, and every deferred-by-choice item fixed (story 42, 2026-11-24).
What remains between ycode and the TS reference is not divergence — it is a short list of
documented, feature-sized gaps in the extension runtime. This file is the plan of action for
closing them, with the same working agreements as the audit: one story per turn, plan approval
before code, hand-verify the TS reference at source, mutation-verify every fix (`-count=3`;
`-race` is broken machine-wide), and the user runs every git command.

The order below is the recommended queue — dependency-driven, not priority-ranked. Any item can
jump ahead if its capability is needed sooner. **Status: F1 ✅ RESOLVED 2026-11-25; F2 ✅
RESOLVED 2026-11-27; F4 ✅ RESOLVED 2026-11-28; F3 ✅ RESOLVED 2026-11-29 — the post-audit
roadmap is CLOSED (all four items resolved). E1 ✅ RESOLVED 2026-11-30 — the live-binary
extension e2e harness (7 production findings found and fixed; see the E1 section).**

---

## F1 — Bridge the action surface to JS — ✅ RESOLVED (2026-11-25)

**Ground truth going in (hand-verified at source)**: the Go machinery was complete and
production-wired — `BindCommandContext` called from `applyExtensionBindings` in all three
modes, `CreateCommandContext` exposing the six command actions — but `CreateCommandContext`
had ZERO callers (commands got the base ctx via the shared `SetToolCtxProvider` provider) and
the six action impls were wired NOWHERE (all modes pass zero-value `CommandContextActions`).
`BuildJSContext` dropped every func-valued entry, so even `ctx.abort()`/`ctx.compact()`/
`ctx.shutdown()` (TS ExtensionContext members, types.ts:298-327) were `undefined` from JS.
TS parity targets pinned at source: only slash-command handlers get ExtensionCommandContext
(types.ts:1066 vs 1079); the switch actions return `Promise<{cancelled}>` (the only source of
`cancelled:true` is a `session_before_switch`/`session_before_fork` veto); `withSession` runs
last on the NEW session's runner.

**Implementation**:
- *Deferred action bridge* (js_runtime.go): a dispatcher goroutine + pure-JS promise
  registry. The shim (`__piMakeAction`, installed in a separate bootstrap eval) returns a
  native Promise and `__piSubmitAction` (Go SetFunc) only enqueues; the dispatcher executes
  OUTSIDE `j.mu` (session switches emit events that re-enter the runtime via ordinary lock
  contention — never inside the submitting handler's Eval, where qjs forbids re-entrancy),
  then settles the promise via `globalThis.__piCompleteAction` from a fresh Eval entry.
  `SetActionExecutor` is the seam (core supplies the runtime-backed switch — the
  SetToolCtxProvider precedent).
- *Probe result*: the qjs eval PUMPS pending jobs across entries — `await ctx.newSession()`
  continuations resume (probe-verified before implementation; pinned by
  TestActionDispatcherResumesAwaitContinuation).
- *ctx rendering* (js_context.go): `abort`/`compact`/`shutdown` as fire-and-forget shims on
  EVERY ctx (they emit events; the story-42 compact precedent); the six command actions as
  dispatcher-backed shims ONLY when the map carries them — the TS interface split falls out
  of which map the caller hands over.
- *Command ctx source* (js_api.go): the command bridge resolves `SetCommandCtxProvider` →
  tool provider → `{"cwd"}`; wired in buildRuntime to `CreateCommandContext()`.
- *Production wiring* (agent_session_runtime.go injectSessionCallbacks — the one place
  holding both runtime and session): runtime-backed default command actions stored on the
  session (the modes' deferred headers said these were wired nowhere — now they are, for all
  three modes at once); explicit `ExtensionBindings.CommandContextActions` (now a pointer)
  overrides. The callbacks honor parentSession/position/withSession; the reload guard carries
  TS's exact wording.
- *ReplacedSessionContext*: gains `Ctx` (the replacement session's `CreateCommandContext`);
  `BuildReplacedSessionContext` renders it + fire-and-forget sendMessage/sendUserMessage;
  `invokeWithSessionCallback` fires the pinned JS fn on the submitting runtime (old
  instance's closure, NEW session's ctx — TS-faithful; nothing closes JSRuntimes mid-switch).

**Bonus bugs (both pre-existing, found by the F1 test matrix)**:
1. **PIValue double-free**: `InvokeFactory` stashes the pi value on `globalThis.__pi`
   (qjs SetPropertyStr consumes the transferred reference) and resets it — the value was
   already dead when every caller's `SafeFree(jsAPI.PIValue())` ran (loadJSExtension + 6 test
   sites). Removed all of them; ownership now matches story-42's rule: InvokeFactory consumes.
2. **get→set→Free ref-accounting bug**: `GetPropertyStr` hands over one reference and
   `SetPropertyStr` consumes it — so `fnVal.Free()` after `obj.SetPropertyStr(jsName, fnVal)`
   left TWO holders on ONE reference (a dangling-property bomb that detonates when the
   scratch global is re-installed). Fixed in `setMethod` (every pi method!) and all six
   buildJSUI shims + the new helpers: never Free after a consuming set.

**Tests**: dispatcher resolve/reject/no-executor/panic-recovery/await-resume pins; event-vs-
command ctx surface (TS split); CreateCommandContext six + silent no-op defaults
(TS bindCommandContext(undefined)); withSession end-to-end through the dispatcher;
BuildReplacedSessionContext rendering + stale-panic degradation; core defaults + override +
payload threading + arg guards + reload guard; commandCtxMap stale recovery.

**Mutations: 8/8 detected** — command closure→base provider, abort shim dropped, completion
id off-by-one, withSession skipped, parentSession dropped, defaults not injected, cancelled
flipped, commandCtxMap recover removed (panic). Build + vet + full suite + `-count=3` green
(one providers WS abort test flakes under ×3 load timing — standalone ×5 green; pre-existing,
untouched by this story).

**Residuals (documented, small)**: `newSession`'s `setup(sessionManager)` callback is not
bridged (SessionManager has no JS rendering); the modes' TUI glue (editor text on
navigateTree, loading animation) does not run for extension-initiated switches; send-shim
arguments coerce via `.String()` (CustomMessage object fidelity is future work); Go's
NavigateTree takes no options (no summarize/instructions variants).

## F2 — pi.exec — ✅ RESOLVED (2026-11-27)

**Ground truth (hand-verified at source — four sketch corrections)**: TS exec is a tiny
self-contained module (core/exec.ts, 107 lines, imported ONLY by extensions/loader.ts:300-303):
`ExecOptions = {signal?, timeout?, cwd?}` — NO `env` option (the child inherits the process
environment), no default timeout; `ExecResult = {stdout, stderr, code, killed}` — `code`, NOT
`exitCode`; it **never rejects** (the promise executor only resolves — even ENOENT resolves
`{stdout:"", stderr:"", code:1, killed:false}`, the catch swallows the error); timeout/abort
both funnel into `killProcess` (SIGTERM; the 5s SIGKILL escalation is dead code in TS — Node
sets `proc.killed` on the first kill), `killed:true` is the sole indicator, signal-death exit
code is null → `code ?? 0`; spawn is direct with `shell:false` (no Windows .cmd special-casing —
that's `shouldUseWindowsShell`, used by the bash tool, never here). Two roadmap premises died:
the executor needs NO seam (it's stdlib-only — the "bash-executor-backed implementation" belief
was wrong; `core/exec.go` was a dead zero-caller v1 duplicate and got DELETED), and the
binding idiom is NOT SetAsyncFunc (see below).

**Implementation**:
- *exec.go (NEW)* — the execCommand port, stdlib-only: no shell, `cmd.Dir` (empty = inherit),
  StdoutPipe/StderrPipe pumps, timer armed post-Start only when `timeoutMs > 0`, kill =
  Signal(SIGTERM) → Kill fallback (the TS escalation skipped as dead code), the
  `waitForChildProcess` port (100ms post-exit pump grace then force-close — a detached
  descendant holding the pipe write-end can never block completion, mirroring bash.go's
  `exitStdioGraceMs`), `exitCodeFromRaw` (-1 = signal death = Node's null → 0), Start-error →
  `{code:1, empty}` and NEVER an error return.
- *pi.exec binding* — a leak-free sync `SetFunc` installed in BuildJSAPI's stub slot +
  `setMethod` copy, capturing the load cwd per extension (TS loader.ts:300-303's exact
  per-instance closure); blocking-synchronous exec (the ui.input idiom — the roadmap's own
  original sketch); result returned as a plain await-compatible value. Pre-aborted signal
  short-circuits to `{code:0, killed:true}` with no run; arg validation throws synchronously
  (Node's spawn-arg observable).
- *BONUS FIX 1 — the qjs SetPropertyStr name-handle LEAK (repo-wide)*: the binding's
  `SetPropertyStr` mallocs the property-name handle (NewStringHandle) and NEVER frees it —
  its GetPropertyStr sibling frees the identical handle. Every set leaked WASM heap; the
  leak is the mechanism behind the F1 incident's allocation sensitivity ("flag-default reads
  silently failed"; "extra SetFunc (dummy also broke it)"). NEW js_property.go:
  `setPropertyNoLeak`/`setFuncNoLeak`/`setAsyncFuncNoLeak` (identical host call + the missing
  free; the F1 ref-consumption contract unchanged) — swapped across ALL extensions call
  sites (production + tests).
- *BONUS FINDING 2 — QJS_Eval AWAITS promise completion values* (eval.c:303-305:
  `JS_IsPromise(result)` → `js_std_await`): an eval ending in a `.then(...)` promise pumps
  jobs until it settles while the caller holds `j.mu` — a guaranteed deadlock for any
  resolution that needs the runtime lock. Documented gotcha; test evals end with a string
  completion value.
- *Install-shape law (bisected to ground)*: the BuildJSAPI→factory window tolerates ONLY a
  leak-free sync install + setMethod copy. Async proxies (their C side compiles a JS template
  per creation), evals, or extra installs — even at bootstrap — corrupt the NEXT factory
  compile (the F1 symptom) unless the per-set leak is fixed first; a 5×5 install-shape matrix
  pinned it. Goroutine+delayed `this.Promise().Resolve` after an async proxy was
  probe-verified WORKING (the F1 "Resolve won't work on native promises" note applies to
  `new Promise` only — proxy promises resolve fine) — but the async proxy's creation cost
  prices it out of the poisoned window.

**Tests**: exec.go pins (stdout/exit-code/stderr collection, ENOENT → code 1 empty, timeout
kill fast + killed:true, cwd honored, `exitCodeFromRaw` matrix, stream-drain deadline) via a
helper-process child (this test binary re-spawned — cross-platform, no shell); JS-level pins
(result key-set exactly stdout/stderr/code/killed, args pass-through, spawn-failure resolves,
timeout kills, pre-abort short-circuit, default-cwd plumbed) — all synchronous, no polling.

**Mutations: 8/8 detected** — timeout not armed, kill call removed, signal-death mapping,
ENOENT swallow, args dropped, pre-abort check, load-cwd default, killed flag (distinct tests
each; M2's first attempt was a no-op mutant — duplicated the block instead of disabling it).
Build + vet + full suite + `-count=3` green (all 12 packages ×3).

**Residuals (documented)**: no live AbortSignal — `signal` is the story-42 `{aborted}`
snapshot, checked once at call time (F4 graduates it); pi.exec parks the JS thread for the
command's duration (TS interleaves) — bound by the `timeout` option, the ui.input precedent;
`.then/.catch` chains on the result don't exist (plain value — `await` is unchanged; TS's own
examples all `await`); Windows kill is TerminateProcess direct-child (TS-faithful — tree-kill
is bash-tool-only); `runtime.assertActive` staleness guard not ported (Go has no extension
unload); the 5s SIGKILL escalation skipped (dead code in TS).

## F4 — Live AbortSignal — ✅ RESOLVED (2026-11-28)

**Ground truth (hand-verified at source — two sketch corrections)**: TS ctx.signal is
`AbortSignal | undefined` — **undefined when the agent is not streaming** (types.ts:313-314;
`Agent.signal` = `activeRun?.abortController.signal`, agent.ts:290-292). A fresh AbortController
per run (agent.ts:452); `Agent.abort()` calls `abortController.abort()` (:297); the controller
is **NOT aborted on natural completion** — it is just discarded, so `signal.aborted` stays false
after a natural end (a fact the sketch missed and the design depends on: Go's runWithLifecycle
likewise never cancels the run ctx on natural completion — agent.go:652-660 — so
`ctx.Err() != nil` is exactly `signal.aborted`). ctx.signal re-resolves at every access
(runner.ts:605-608). The listener pattern is real and used in the reference examples — but on
the **tool-execute arg-3 signal**, not ctx.signal (`signal?.addEventListener("abort", onAbort,
{once:true})` + `removeEventListener` cleanup, ssh.ts:102/sandbox:182/subagent:379; the callback
arg is never read), and the primary documented ctx.signal use is pass-through to abort-aware
ops (`pi.exec(..., {signal})`, docs extensions.md:748, 1743). No `signal.reason` /
`throwIfAborted` usage anywhere in the extension docs/examples. The Go agent loop passes the
SAME ctx value to tool execute (`executePreparedToolCall(prep, signal)` ← `RunAgentLoop
(signal=runCtx)`) — ctx.signal and the tool arg-3 signal share one abort source, exactly like
TS's single signal object.

**Design driver (why a SetFunc facade was impossible)**: a SetFunc-backed `aborted` would be a
METHOD, breaking `if (signal.aborted)` truthiness, and function props are dropped by
JSON.stringify — which would silently break pi.exec's pre-abort check; and Go has no JS-value
identity API for removeEventListener matching. So the facade is built by a small JS shim eval
at ctx-build time (the proven `__piMakeAction`/actionShim pattern — handler-time window): a
real ES getter for `aborted`, JS-native identity matching + once + splice, and a plain
`__piSignalId` number prop as the Go-side marker (survives JSON: getters are read by
JSON.stringify, so the facade stringifies `{aborted:<live bool>, __piSignalId:N}` — the
snapshot fallback in pi.exec stays live too).

**Implementation**:
- *js_runtime.go*: `jsSignalState` registry — one abort state per run ctx, keyed by the ctx
  VALUE so ctx.signal and the tool arg-3 facade share one state (TS same-object parity);
  entries tiny, never pruned (one per run with a signal-bearing ctx build — same magnitude as
  the F1 holder pins, documented negligible). `__piSignalAborted`/`__piSignalWatch` SetFuncs
  (the `__piSubmitAction` contract: never block, no qjs beyond arg reads); a THIRD bootstrap
  eval ("signal.js", the shims.js/actions.js precedent — safe post-leak-fix) installs
  `__piMakeSignal(id)` + `__piSignalListeners` + `__piFireSignal(id)` (Node dispatch semantics:
  per-listener try/catch, once-spliced before its call). The watcher goroutine (armed once per
  state, `sync.Once`) selects ctx.Done vs j.quit and fires via `globalThis.__piFireSignal(id);
  "fired";` from a fresh Eval entry — the completeAction shape verbatim. If the signal is
  ALREADY aborted at registration, no watcher starts (Node fires no retroactive abort events).
- *js_context.go*: the story-42 `{aborted}` snapshot render → `buildJSSignal(sig)` (actionShim
  template: register state → lock j.mu → Eval `__piMakeSignal(id)` → return consumed value).
  Nil ctx → property omitted (TS undefined when idle — was already correct).
- *js_api.go*: pi.exec resolves `om["signal"]["__piSignalId"]` → live pre-abort read + the
  abort ctx passed into execCommand (plain `{aborted}` maps keep the snapshot fallback); the
  tool bridge renders arg 3 as the live facade from the runner ctx map's signal ctx (no run
  signal → the old `{aborted}` JSON snapshot — unit tests calling Definition.Execute directly
  keep working). `CallToolExecuteWithJSCtx` accepts `*qjs.Value` → stashed on
  `globalThis.__jscall_signal` + inline reference in the flat 5-array (the `__jscall_ctx`
  mechanism verbatim; both consumed-ref ownership).
- *exec.go*: `execCommand(..., abortCtx context.Context)` — entry pre-check (already-cancelled
  → `{code:0, killed:true}` no spawn, the TS exec.ts:66-68 observable) + an abort-watch
  goroutine funnelling ctx.Done into the SAME killProcess as the timeout (exec.ts:78-81;
  killed:true is the sole indicator for either).

**Tests**: exec pins (mid-run abort kill fast + killed:true; pre-abort short-circuit no-spawn);
facade pins (aborted live across cancel on the SAME object; add/removeEventListener functions;
`__piSignalId` survives JSON while listener methods drop — like TS's prototype methods);
end-to-end listener fire through the watcher with a post-fire listener staying silent (Node
no-retro-dispatch); once-removal pinned via a manual `__piFireSignal` re-invocation;
pi.exec id-path pre-abort + mid-run abort kill (eval on its own goroutine — only the id path
can kill mid-run); tool arg-3 facade shape + the shared-state pin (arg-3 `__piSignalId` ===
ctx.signal's); ScrubRunnerCtx still drops signal (roadmap regression).

**Mutations: 8/8 detected** — aborted getter const-false; `__piMakeSignal` eval dropped;
watcher spawn no-op'd; fire eval skipped; once-splice dropped (manual re-fire); exec id-path
dropped (mid-run kill dies); execCommand abort-watch goroutine dropped; pre-abort check
dropped. Build + vet + full suite + `-count=3` green.

**Residuals (documented)**: listener-fire latency = the next runtime entry (~immediate when
idle, after the current eval when parked — TS dispatches synchronously on abort); no
`reason`/`throwIfAborted` (no reference usage in the extension surface); a run that ends
naturally with listeners armed parks one tiny watcher goroutine until Close (ctx never
cancelled on natural completion); the signal-state registry grows one tiny entry per run;
event-payload signals (`session_before_compact`/`session_before_tree`, types.ts:541/578) stay
JSON-dropped (their payloads cross the bridge as JSON — a facade cannot ride a JSON bridge);
`pi.exec` parks the JS thread for the command's duration (F2 divergence, unchanged — the
abort kill now bounds it).

## F3 — OAuth login-callback bridge — ✅ RESOLVED (2026-11-29)

**Ground truth (hand-verified at source)**: the TS contract is fully generic over the oauth
registry — `pi.registerProvider(name, {oauth: {name, usesCallbackServer?, async
login(callbacks), async refreshToken(credentials), getApiKey(credentials)}})` (the documented
shape, extensions.md:1575-1595); registration forces id = provider name and
`registerOAuthProvider(oauthProvider)` stores the object unconditionally (model-registry
ts:857-864 — a bridged config overwriting a BUILTIN id's entry is legal TS);
`authStorage.login` awaits `provider.login(callbacks)` and stores `{type:"oauth", ...creds}`
(extra keys survive — TS OAuthCredentials carries `[key: string]: unknown`); refresh goes
through `provider.refreshToken`/`getApiKey` under a storage lock (auth-storage.ts:400-419 —
the still-valid shortcut checks `Date.now() < cred.expires`); the dialog provides
{onAuth, onPrompt→Promise<string>, onProgress, onSelect, onManualCodeInput, signal=dialog.signal}
(interactive-mode.ts:4720-4760), and a builtin lifecycle is onAuth → MINUTES-long
`await onManualCodeInput()` → onProgress → return creds. Go's gaps (agent-mapped, load-bearing
spots hand-verified): (a) JS functions drop at the JSON bridge — `jsProviderConfigToGo`
stringifies the config, so login/refreshToken/getApiKey never reached Go and
`ProviderConfig.OAuth any` stayed nil; (b) **the trap**: `applyProviderConfig` called
`oauth.RegisterOAuthProvider(providerName)`, whose restore-builtin-or-DELETE semantics
(llm index.go:55-65) made a bridged provider fail /login "unknown OAuth provider" — the exact
inverse of TS's object registration; (c) `UsesCallbackServer` had ZERO Go consumers;
(d) no Go-awaits-JS-promise path existed (`fireJSON` stringifies a returned Promise as "{}").

**The reverse-invocation contract (the design heart)**: a minutes-long flow cannot park the JS
thread (j.mu would freeze every handler and emit) and a goroutine cannot invoke JS
(non-reentrancy). So Go fires the pinned login fn inside ONE short fresh Eval — only the fn's
SYNCHRONOUS prefix runs; its `await`s pend as promises (the eval's completion value is the
string "started", never a promise — the F2 QJS_Eval await-deadlock gotcha) — then the runtime
goes IDLE while the Go dialog blocks for minutes in its own goroutine. The callbacks object is
built by the FOURTH bootstrap eval ("oauth.js", the shims/actions/signal precedent):
`__piMakeLoginCallbacks(callId)` — onAuth/onProgress fire-and-forget via `__piLoginNotify`
(the __piSubmitAction never-block contract); onPrompt/onSelect/onManualCodeInput return plain
JS promises registered in `__piPendingWaits[callId]` + notify Go (the __piPendingActions
mechanism — NO async proxies); `signal` is the F4 live facade over the caller's cancel ctx
(stashed on `__oauth_signal`, consumed by the begin eval). Each user answer settles the next
pending wait via `SettleOAuthWait` (the completeAction shape: fresh Eval, job pump runs the
login fn's continuation); the final credentials arrive through the fn's promise
`.then` → `__piCallDone` (a Go SetFunc) → DoneCh. The JS thread never parks for the flow's
duration. Registration pins the functions via `pinCallable` during the factory's Eval (the F1
command-registration precedent) into `JSOAuthHandles` (types.go) — OAuth counts as present iff
a login fn exists (a functionless JSON oauth object is nil'd, TS would throw at login time).

**Implementation**:
- *extensions*: js_runtime.go pending-call registry + `__piLoginNotify`/`__piCallDone`
  SetFuncs + the "oauth.js" bootstrap eval; NEW js_oauth.go — `OAuthCall`{NotifyCh buffered
  64 non-blocking, DoneCh buffered 1}, `BeginOAuthLogin(handle, signalFacade)` /
  `BeginOAuthRefresh(handle, credsJSON)` / `SettleOAuthWait(callID, ok, rawAnswer)` (every TS
  wait resolves a plain string — no JSON parsing in the shim) / `CancelOAuthWait` =
  settle(false, "Login cancelled") — the TS manualCodeReject observable; Close delivers a
  failure to every pending call; `SignalFacade(ctx)`, `CallOAuthGetApiKey` /
  `CallOAuthModifyModels` (sync fireJSON under j.mu — args ride UNQUOTED: fireJSON embeds the
  args JSON as a JS literal, so the objects arrive as real objects); `ParseOAuthCredentialsJSON`
  / `OAuthCredentialsJSON` (refresh/access/expires by key, every other key → Extra).
- *core*: NEW agent_session_js_oauth.go — the choreography (a pump goroutine routes notifies
  to the dialog's OAuthLoginCallbacks and settles each blocking wait with the user's answer;
  blocking callbacks hold the pump — by design; ctx cancel → CancelOAuthWait + the dialog's
  select-vs-ctx.Done returns the error, settling as a rejection); `extensionJSRuntime()`
  late-bound via resourceLoader; the flush conversion (providerActions closure) turns
  `*JSOAuthHandles` into a delegating `*OAuthProviderConfig`; model_registry.go gains
  `UsesCallbackServer` + `oauthProviderAdapter` (implements llm.OAuthProviderInterface over
  the func fields; ModifyModels converts value/ptr model slices; nil func = TS-optional
  identity) and `applyProviderConfig` now calls the NEW
  `oauth.RegisterOAuthProviderObject(adapter)` (llm index.go — TS
  `oauthProviderRegistry.set(provider.id, provider)`) — **the trap fixed**;
  RegisterOAuthProvider(id) keeps its restore-builtin-or-delete semantics for its other
  callers.
- *interactive*: `loginProviderUsesCallbackServer` — the FIRST Go consumer of the flag; on
  auth, callback-server providers arm the paste input alongside the URL (TS
  interactive-mode.ts:4724-4739 parity — the paste lands via promptCh into the fn's next
  OnPrompt/OnManualCodeInput).

**BONUS FIXES (two pre-existing refresh-path bugs, found by the F3 end-to-end test)**:
1. `refreshOAuthTokenWithLock`'s still-valid shortcut (auth_storage.go:447) had DROPPED TS's
   expiry check (auth-storage.ts:418 `Date.now() < cred.expires`) — it proxied expiry through
   a non-empty-Access test, so an expired token with a non-empty Access stayed on the shortcut
   forever — AND returned an internal `OAuthCredential` VALUE that the `*oauth.OAuthCredentials`
   assertion at :497 could never match: the refresh path could never serve a key at all.
   Fixed: expiry-gated (`getCurrentTimeMillis() < cred.Expires && cred.Access != ""`) +
   returns the llm-typed credential; the dead `oauth_GetApiKey` helper removed.
2. The creds map built for `GetOAuthApiKey` (auth_storage.go:459) set `Access: value.Refresh`
   — the refresh fn received the REFRESH token as its access token; TS builds the map
   verbatim. Fixed to `Access: value.Access`.

**Tests**: extensions (handles pinned + name/usesCallbackServer through the bridge; no-login
oauth → nil; the full login choreography auth→prompt→settle→progress→done with Extra keys;
cancel; onSelect settles as a rejection; the signal facade reading aborted live; refresh
round-trip; getApiKey sync; Close delivering to pending calls; creds parse/round-trip);
core (the END-TO-END chain: JS extension → flush → adapter in the oauth registry [the trap
assertion] → AuthStorage.Login drives the JS flow through dialog-shaped callbacks → creds
stored in a t.TempDir auth.json with Extra → GetApiKey via the JS getApiKey → expired →
refresh via the JS refreshToken → persisted; registry semantics: bridged overwrite of a
builtin id is TS-faithful, Reset restores); interactive (the UsesCallbackServer read +
paste-arm render pin).

**Mutations: 8/8 detected** — oauth handles not pinned; begin eval never calls the fn;
notify dropped (no auth/prompt events); settle resolves nothing; creds parse drops Extra;
GetApiKey delegate returns ""; UsesCallbackServer flipped; adapter not registered (the
delete-trap restored). Build + vet + full suite + `-count=3` green.

**Residuals (documented)**: no mid-login select UI — a JS login fn's `callbacks.onSelect`
settles as a rejection ("onSelect is not supported in this build"); TS builtins never call it
and Go's OAuthLoginCallbacks has no OnSelect — a future select UI would resolve the wait with
the chosen option id. A bridged refresh fn must not await host-deferred promises (nothing
will settle them — TS's refreshToken(credentials) has no callbacks either; pure-JS awaits
settle in the begin eval's own job drain, pi.exec-backed steps run sync inside the eval —
the TS event-loop constraint parity: a sync-blocking login/refresh fn blocks the TS event
loop identically). JSON static extension configs cannot carry login fns (same as TS — the
functions only exist in factory code). Re-registration pins fresh handles (the holder
accumulates — same magnitude as command re-registration). NotifyCh overflow drops events
(human-paced; 64 slots). Fire latency for the FINAL credentials = the settle eval that
released the last wait (the job pump), otherwise the next runtime entry.

**This closes the post-audit roadmap: F1→F2→F4→F3 all resolved.**

---

## E1 — Live extension e2e harness — ✅ RESOLVED (2026-11-30)

The roadmap was closed, but every F1–F4 feature had only in-process (package-level) test
coverage — no test had ever run a real JS extension through the COMPILED binary. E1 built
the repo's first e2e package (`packages/coding-agent/src/e2e`, black-box, test-only): a
generated demo extension exercising the whole surface, driven over the real interfaces —
RPC JSON lines (`get_commands`/`prompt`/`get_available_models`/`get_messages`/
`extension_ui_request`/`extension_ui_response`), print mode (`-p`), stderr diagnostics,
exit codes — with a local scripted SSE server standing in for the openai-completions wire
via a models.json custom provider (`baseUrl` is the FULL chat-completions URL — used
verbatim), fully offline under `YCODE_CODING_AGENT_DIR` sandboxes (never the real
`~/.ycode`). Scenarios: registration + bridged-provider availability (sandbox auth.json
seeded — TS-faithful: oauth providers' models are hidden until auth exists),
command path (`/cmd` + `ctx.ui.notify` + `pi.exec` of the binary itself + the waitForIdle
action shim + the RPC input-dialog round-trip), full agent turn with a scripted
`tool_call` (arg-3 signal facade shape pinned from inside the real loop), print-mode turn,
broken-fixture startup, RPC abort mid-turn. Runs always-on with the standard suite
(ephemeral ports, bounded waits, clean EOF shutdown; env-guard `YCODE_E2E` is the
documented fallback if it ever proves flaky under load).

**E1 was the story's real payload — SEVEN production findings, all shipped features were
broken in the real binary despite fully green in-process tests:**

1. **The binary loaded ZERO extensions.** The stub-era `PackageManager` interface (2-arg
   `ResolveExtensionSources`) matched NO implementation and no caller ever wired one —
   `l.packageManager` was structurally always nil, so `-e` paths, settings extensions, and
   `.ycode/extensions` auto-discovery were all silently dropped (the "Extension path does
   not exist" check on `additionalExtensionPaths` was the only live extension-path code).
   Fix: `NewDefaultResourceLoader` always owns a `DefaultPackageManager` (TS
   resource-loader.ts:212-216), the interface reshaped to the concrete signatures with
   error propagation out of `Reload`, and the dead stub-era comment retired.
2. **Three copies of the same `path.resolve` translation bug** (`Join`+`Abs` where TS uses
   `resolve`, which passes absolute inputs through): `resolvePathFromBase`,
   `resolvePath`, and the loader's `resolveResourcePath` — absolute `-e` paths became
   `cwd+abs` garbage (silently skipped, or doubled so badly the load error surfaced with a
   mangled path). Fix: `filepath.IsAbs → Clean` in all three.
3. **`fastschema/qjs` v0.0.6 `Value.JSONStringify()` reads freed WASM heap** — its C
   helper frees the C string and THEN returns the pointer to it (helpers.c:583-608); the
   prefix bytes are freelist bookkeeping by read time (`invalid character '\x02'`).
   This is very plausibly the deep mechanism behind the F1-era "flag-default reads
   silently failed" corruption saga (`jsValueToGo` fed flag defaults through it). Fix:
   `stringifyValue` (5th bootstrap eval `stringify.js` installs `__piJSONStringify`;
   Go calls it via `Value.InvokeJS` — the QJS_Call machinery, no Eval, safe inside
   SetFunc callbacks — and reads via `String()`, the QJS_ToCString path that does NOT
   free before read). All four `JSONStringify()` call sites swapped. Residual: the
   binding's `String()` leaks its C string (no exported `QJS_FreeCString`) — pre-existing,
   binding-level, not addressable without patching the prebuilt wasm.
4. **The services-level pending-registration drain dropped oauth handles** — it ran
   BEFORE the session's bind flush and emptied the queue through the raw
   `providerConfigToInput`, so every bridged provider failed validation ("apiKey or oauth
   is required") in the binary while the F3 tests (driving bindExtensionCore directly)
   passed. Fix: shared `providerConfigToRegistryInput` used by both paths.
5. **`session_start` was silently dropped at every emission** — `Runner.Emit` dispatches
   `event.(map[string]any)["type"]`; the typed `SessionStartEvent` struct never matched
   it, and the fresh-session default didn't even set `Type`. Fix: `sessionStartEventMap`
   (json-tags conversion) at all three emission sites + `Type: "session_start"` in the
   default.
6. **`ctx.ui` was undefined for EVERY real session handler** — `CreateContext` stored
   `ctx["ui"]` as a struct VALUE while `BuildJSContext` asserts `*ExtensionUIContext`;
   the in-process ui tests pass because they hand-build ctx maps with a pointer. Fix:
   store a pointer to a copy.
7. **Extension tool results reached the model as a Go `%v` dump of the response map** —
   `definitionContent` never unwrapped the JS-bridge ToolResponse shape
   (`{"content":[...],"details":…}`; TS needs no conversion — the ToolResponse IS the
   AgentToolResult). Fix: `toolResponseContent` (text blocks convert; other blocks
   survive as their JSON; details ride through) + shared `definitionToolResult`.
   BONUS: `jsToolDefToGo` read absent string props unguarded — the binding's `String()`
   renders JS `undefined` as the literal text `"undefined"` ("promptSnippet: undefined"
   leaked into the system prompt's tool list) — every def prop read now `IsString`-guarded.

**Tests**: NEW `e2e` package (5 scenarios above; the RPC prompt responds at PREFLIGHT —
turn completion rides the `AgentSessionEvent` stream with PascalCase keys, so the harness
waits for `agent_end`, not the per-round `turn_end`); NEW `js_stringify_test.go` (content
pins, cyclic→error, a 200-iteration allocation-churn round-trip through the REAL
`jsProviderConfigToGo` — the corruption killer — and the full-chain registration shape);
NEW `agent_session_sessionstart_test.go` (session_start delivery through BindExtensions
with a recording UI stub). **Mutations 10/10 killed**: default-PM removed; both IsAbs
branches disabled; stringify.js bootstrap gutted; `jsProviderConfigToGo` reverted to
`JSONStringify()` (the churn test corrupts it); drain reverted to the raw conversion;
fresh-session `Type` blanked; `sessionStartEventMap` gutted; `ctx["ui"]` reverted to a
value; `promptSnippet` guard removed (def carries "undefined"); `toolResponseContent`
gutted (print mode `%v`-dumps). Build+vet+full suite+`-count=3` green. Gotcha recorded:
`go fmt ./pkg/...` blanket-runs reformat the repo's deliberately hand-formatted files —
revert everything outside the story's own file list (done here; 130+ files restored).

**Residuals**: the oauth login FLOW stays TUI-only (no headless entry to
`authStorage.login` — live-binary coverage = registration + seeded-auth availability);
the binding's `String()` C-string leak (binding-level); RPC `prompt` is fire-and-forget
at preflight (TS protocol parity — clients ride the event stream); the e2e suite adds
~25–45s to the full run (always-on by choice; env-guard documented as the fallback).

**This closes E1: the extension runtime is verified live, and the seven findings it
exposed are fixed.**

---

## E2 — e2e over session persistence, compaction, steering, RPC edge — ✅ RESOLVED (2026-12-10)

E1 proved the harness finds real bugs; E2 pointed it at the surface E1 didn't cover. NEW
scenarios (all live-binary + scripted SSE provider, always-on): **S8** session
persistence/resume (persisted turn → JSONL header/entry asserts on disk → second process
`--session <path>` sees the prior transcript → `new_session`/`switch_session` over RPC
with the extension's `session_start` notify pinning reason "startup"/"new"/"resume");
**S9 ×4** compaction — manual (settings profile `reserveTokens:400/keepRecentTokens:200`,
summarize-request shape asserted on the wire, summary-first transcript rebuild, session
file gains the compaction entry, second compact errors "Already compacted",
post-compact turn wraps the summary), auto-threshold (final-chunk `usage` deterministic
trigger; `set_auto_compaction false` suppresses), extension override
(`session_before_compact` returns `{compaction:{…}}` → no LLM summarize call),
error path (HTTP 500 on the summarize → `compaction_end` carries the error);
**S7** steering/follow-up (two steers + a follow-up queued mid-tool-turn; arrival-order
FIFO + one-at-a-time delivery across LLM rounds; follow-up only at would-stop; abort
does NOT clear the queue — TS `clearQueue` is TUI-only — and the next prompt's entry
poll delivers the survivor);
**S10** RPC edge commands (unknown command correlates on `command` because the error
reply's id is empty, the two honest "not yet supported" stubs, `set_session_name`,
`get_session_stats`, `bash`). Harness grew: `startRPCSession`, `writeSettings`,
`readSessionFile`, `longText`, `usageChunks` (final-chunk usage → deterministic
auto-compaction), `failFrom` (fail ALL requests from an index — an index-only fail let
the provider's RETRY land on a benign slot), ordinal waits (`waitEventN`/`waitAgentEndN`
— a plain `pumpUntil` matches stale history and desyncs multi-run scenarios), and
`dumpTrace` (classified event-line diagnostics that cracked this story's hang).

**E2 exposed ELEVEN production findings, all fixed:**

1. **F-A** — wire typo `ComapctionError` (event field; every compaction_end error
   serialized under a misspelled key). Renamed `CompactionError` (emissions + TUI bridge
   + interactive orchestrator + tests).
2. **F-B** — `get_state.pendingMessageCount` hardwired 0. `PendingMessageQueue.Len()` +
   `Agent.SteeringQueueLen/FollowUpQueueLen` + session `PendingMessageCount()` wired into
   `buildState` (TS agent-session.ts:1366).
3. **F-C** — the extension `session_before_compact` override was doubly dead: `Emit`
   only ever returned `{cancel:true}` results, and the caller's
   `m["compaction"].(*compaction.CompactionResult)` assert can never match a JS-bridged
   map. Fix: `Emit` captures the last non-nil result for the four `session_before_*`
   events with cancel short-circuit (TS runner.ts:680-712) + `compactionResultFromBridge`
   converts the map (summary required; `FirstKeptEntry.ID`, tokensBefore, details).
4. **F-D** — `PendingMessageQueue.Clear()` had an EMPTY body: `Agent.Reset`,
   `ClearSteeringQueue/FollowUpQueue/AllQueues` all silently kept queued messages.
5. **F-E** — compaction error strings were Go-invented casing; now TS-exact
   ("Already compacted" / "Nothing to compact (session too small)").
6. **F-H** — the provider stores streamed blocks as POINTERS (`*TextContent`
   /`*ThinkingContent`/`*ToolCall`, mutated in place across deltas), and every
   value-only type switch in the compaction package silently missed them: observed live
   as EstimateTokens=0, `[Assistant]:` lines dropped from the conversation serialization,
   and EMPTY summaries. Pointer twins added in `EstimateTokens`,
   `extractTextFromContent`, `SerializeConversation`, `ExtractFileOpsFromMessage`
   (+ `pointer_blocks_test.go` building the provider's actual shapes).
7. **F-J** — an explicit (non-default) session dir was never created: the constructor
   `MkdirAll` only ran on the default path (which `GetDefaultSessionDir` creates anyway)
   and `persistEntry` swallows the open error — custom-dir embedders persisted NOTHING.
   Constructor `os.MkdirAll` in the explicit branch (TS session-manager.ts:685-689) +
   unit test.
8. **F-K** — Prompt runs hardcoded `createLoopConfig(true)`, skipping the loop-entry
   steering poll, so a steer that survived an abort was delivered one LLM round late;
   TS passes `skipInitialSteeringPoll` only on the Continue path (agent.ts:347). Fixed
   to `false`; pinned by `abort_resume_test.go` (steer survives abort → the NEXT
   prompt's request carries it).
9. **F-L** — an aborted run emitted `agent_end` TWICE: the loop's stream-error and
   aborted-stop paths emitted agent_end AND returned nil, so the
   `RunAgentLoop`/`RunAgentLoopContinue` boundary emitted a second one. TS emits exactly
   one per run (the loop throws; `handleRunFailure` owns the single agent_end,
   agent.ts:487). Downstream this also ran the session's retry/compaction checks twice
   per failure. Inner emits removed; the boundary owns the emission.
10. **F-M** — the session queue mirrors were a data race: `queueSteer/queueFollowUp`
    (RPC goroutine) appended + snapshotted unlocked while the agentEventQueue consumer
    reconciles them on `message_start` and `get_state` reads the count from a third
    goroutine (TS is single-threaded). `queueMu` guards the mirrors; the queue-time
    snapshot is atomic with the append, so a `queue_update` can no longer race the
    drain. S7's queue_update content asserts are deterministic because of this.
11. **F-N** — RPC commands ran on a goroutine PER LINE (`go srv.handleLine(line)`),
    which is NOT the TS `void handleInputLine(line)` semantics: a JS async fn's
    SYNCHRONOUS prefix still executes in arrival order on the single thread, so
    back-to-back steer/follow_up commands queue FIFO in TS — Go's goroutines reordered
    them (observed live under `-count=3`: the post-tool drain delivered steer #2 before
    steer #1 — req2 carried the wrong steer, deterministically 3/3 while standalone
    runs won the scheduling lottery). Fix: ONE dispatcher goroutine runs every stdin
    line INLINE in arrival order; only the genuinely long-running commands (compact
    summarize, bash, dialog-bound switch/fork/clone/new_session, and the aborts —
    preemption is their point; prompt already spawns internally) hop to their own
    goroutine. Plus the SDK half: `PendingMessageQueue` Enqueue (dispatcher) raced
    Drain (loop goroutine) — the queue now carries its own mutex.

**Tests**: the four e2e scenarios above; unit tests for queue Len/Clear/Drain +
Agent accessors (F-B/F-D), `compactionResultFromBridge` (F-C), the Emit capture contract
(F-C), and the F-J constructor. Build+vet+full
suite+`-count=3` green. Flake hardening under load: the abort scenarios' slow-turn
responses went 1.2s/1.5s → 4s so the abort always lands mid-flight (if the response
completes first, the post-turn poll drains the steer and pending-count asserts flake),
and the S7 fixture tool gained a `sleepMs` busy-wait param — a millisecond tool could
finish before the steer commands arrived, legitimately leaving req2 steer-less
(observed once under `-count=3`).

**Mutations 10/10 killed**: F-A wire key re-typo'd (the pin's failure dump even shows
the historical `ComapctionError` key live); F-B `PendingMessageCount` hardwired 0; F-C
Emit capture removed AND `compactionResultFromBridge` nil'd (two mutants); F-D `Clear`
body emptied; F-E strings lower-cased; F-H pointer cases dropped; F-J `MkdirAll`
removed; F-K skip-flag restored to `true`; F-L inner agent_end re-added. Two mutants
were NOT deterministically killable, documented instead: F-N's dispatcher revert
(goroutine start is usually FIFO in practice — the recorded evidence is the pre-fix
baseline's 3/3 inversion failure; the fix is provable by construction: one dispatcher
goroutine = arrival order = TS sync-prefix semantics; the Enqueue-mutex-less companion
mutant also passed `-count=3`) and F-M's session `queueMu` (memory-model only —
invisible without `-race`, broken machine-wide). A harness gotcha F-L's mutation
exposed: `p.lines` is only drained by wait functions, so a countEvents-only poll
window can miss events still sitting in the channel buffer — settle windows must
`waitEventN` (drain) and THEN count. The harness gained receive timestamps (`_t` per
recorded line, shown by `dumpTrace` as `@hh:mm:ss.mmm..`), which cracked this
diagnosis; also from F-L's mutation hunt: the abort flows through the provider's
aborted-stop message (`handleOpenAICompletionsError` sets StopReason=aborted), so the
double-emission mutant belongs in the loop's stop-reason path, not the stream-error
path.

**Residuals**: streaming delta events still serialize as `{"EventType":"unknown"}`
(documented E1 divergence); PascalCase wire keys vs TS lowercase (accepted since E1);
`persistEntry` still swallows write errors silently (F-J notes it — a persist-failure
notice is future work); the stream-error path emits turn_end+agent_end but NOT the
failure assistant message's message_start/message_end (TS emits all four via
handleRunFailure); `EnvSessionDir` is declared but never consulted by the runtime (F-J's
else-branch is reachable via the SDK API, not the CLI); queue_update drain-side
snapshots naturally show post-removal state (cosmetic).

**This closes E2: session persistence, compaction, steering/follow-up queues, and the
RPC edge commands are verified live; the eleven findings they exposed are fixed.**

---

## S1 — Misspelled settings keys (quietStartup / clearOnShrink) — ✅ RESOLVED (2026-12-10)

**Ground truth going in**: two JSON tags in `core/settings_types.go` diverged from TS
(settings-manager.ts:35,90): `Settings.QuietStartup` was `json:"queitStartup"` and
`TerminalSettings.ClearOnShrink` was `json:"cleanOnShrink"`. A user's `quietStartup` /
`terminal.clearOnShrink` was silently ignored. clearOnShrink was doubly dead: no Go
getter existed and the live pi-tui engine only read `PI_CLEAR_ON_SHRINK`
(tui/engine.go). No legacy-key migration needed: Go has no setters for either key, so it
never wrote the misspellings.

**Fix**:
- Tags corrected to `quietStartup` / `clearOnShrink`.
- `SettingsManager.GetClearOnShrink()`: TS order (settings-manager.ts:936-942). The
  setting wins when present, even `false`; otherwise `PI_CLEAR_ON_SHRINK=1`.
- `Orchestrator.applyTerminalSettings()` pushes it into the engine at the three TS sites:
  construction (interactive-mode.ts:364), `rebindSession` (:1551) and after a successful
  `/reload` (:4837). It is called OUTSIDE `engine.Mutate`, because `SetClearOnShrink`
  takes `renderMu`, which `Mutate` already holds (calling it inside would deadlock).
- `tui.TUI.ClearOnShrink()`: a read accessor for tests, following the `FullRedraws`
  precedent.

**Tests**: `TestQuietStartupReadsTSKey`, `TestClearOnShrinkReadsTerminalKey` (4-case
precedence table), `TestApplyTerminalSettingsClearOnShrink` and
`TestApplyTerminalSettingsNilSettings`. **Mutation-verified** (`-count=3`, all killed):
M1 revert quietStartup tag; M2 revert clearOnShrink tag; M3 drop env fallback; M4 env
beats setting; M5 drop the engine push. The rebind and reload call sites were verified by
reading only; they can't be killed by a unit test without a runtime.

**Residuals**: no `SetQuietStartup`/`SetClearOnShrink`, so the live `/settings` selector
still omits both toggles (deliberately, per interactive/settings_selector.go header). The
legacy Bubble-Tea path (`YCODE_TUI=bt`) still doesn't apply clearOnShrink.

---

## S2 — `/exit` missing from the slash-command list — ✅ RESOLVED (2026-12-10)

**Ground truth going in**: the live pi-tui handler already treats `/quit`, `/exit` and `/q`
as quit (interactive/slash.go). But `core.BuiltinSlashCommands`, which feeds autocomplete
and `/help` in both TUIs, listed only `quit`, so `/exit` was never suggested. The legacy
Bubble-Tea handler (core/tui/app_commands.go) matched only `/quit`. TS lists only `quit`,
so `/exit` is a Go-side addition, like `/context` and `/debug`.

**Fix**: added `{Name: "exit", Description: "Quit <app> (alias of /quit)"}` after `quit`.
The BT handler now matches `case "/quit", "/exit"`, so BT doesn't autocomplete a command
and then report it as unknown. `/q` stays a hidden shortcut and isn't listed.

**Tests**: `TestBuiltinSlashCommandsListExit` and `TestHandleSlashCommandExitQuits` (BT,
both aliases return `tea.QuitMsg`). **Mutation-verified** (`-count=3`, both killed): M1
removes the list entry; M2 reverts the BT case to `/quit` only.

---

## P1 — Agent presets: framework + `forge` + `bare` + custom presets — ✅ RESOLVED (2026-12-11)

Story 1 of 5 (next: `/presets` manager, `workshop`, `pipeline`, MCP client). A preset is a
named bundle of tools, skills, extensions and a prompt tweak. It is chosen when a session
starts and pinned in that session. pi has no built-in equivalent; the closest thing is its
`examples/extensions/preset.ts`, whose file locations and project-wins rule we copy.

**Behaviour**:
- **Selection:** `--preset <id>`, then the `defaultPreset` setting, then `forge`. An
  unknown id gives a warning and falls back to `forge`.
- **Pinning:** a full flattened copy goes into the session header (`"preset": {...}`).
  Resume, fork, branch and `ForkSession` keep it, even if the definition is edited or
  deleted later. There is no switching inside a session.
- **Inheritance:** a fresh session whose header names a `parentSession` takes the parent's
  copy. Legacy and imported sessions with no copy are resolved fresh and then stamped.
- **CLI flags win:** `--tools`, `--no-tools`, `--no-builtin-tools` and `--system-prompt`
  replace the matching part of the preset. Explicit `-e` / `--skill` paths are never
  filtered out.
- **Footer:** line 1 shows `• preset: <id>`.

**Built-ins**:
- `forge`: all fields nil, so it is identical to having no preset.
- `bare`: tools `[bash, read]`, no skills or extensions, and a one-line `replace` prompt.
  It keeps AGENTS.md.

**Custom presets** live in `~/.ycode/agent/presets.json` and `<cwd>/.ycode/presets.json`.
The project file wins. Problems in either file become warnings, never errors.
```json
{ "logo": { "description": "Logo design", "base": "bare",
            "tools": ["read","write","bash"], "skills": ["brand-kit"], "extensions": [],
            "mcp": [], "prompt": { "mode": "append", "text": "You are a logo designer…" } } }
```
Field rules:
- `base` is `forge` or `bare` (default `forge`).
- An omitted field inherits from `base`. `[]` means none. A list is an allowlist.
- Extensions match by file name, or by the parent dir for `index.*`.
- `mcp` is stored but ignored until story 5.
- Built-in ids can't be redefined.

**Code**:
- `core/presets.go`: the types, loader, resolver and skill/extension filters.
- `SessionHeader.Preset` with `GetPreset`/`SetPreset`. `SetPreset` rewrites the file if the
  header has already been flushed. Also adds `ReadSessionHeader`.
- `cmd/ycode/presets.go`: resolution and application inside `createRuntimeFactory`. The
  factory now builds the SettingsManager up front and passes it to the services.
- `--preset` flag, `defaultPreset` setting, and the footer segment.

**Deviation from the plan**: the loader runs `SkillsOverride`/`ExtensionsOverride` before
it attaches `SourceInfo`. So the "keep CLI-loaded items" rule matches paths under the
CLI-provided paths instead of checking `Source == "cli"`. Inline (`<inline:N>`) extensions
are always kept. The prompt is applied through `SystemPromptOverride` /
`AppendSystemPromptOverride`. That way the text is never stat'ed as a path, and a
discovered APPEND_SYSTEM.md still applies.

**Tests**:
- `core/presets_test.go`: merging, inheritance, warnings, selection, filters, header pin
  round-trip, branch/fork copy, and the setting.
- `cmd/ycode/presets_test.go`: the real factory runs bare, forge, `--tools` beating the
  preset, `defaultPreset`, resume with the preset deleted, parent inheritance, loader
  mapping, and tool mapping.
- Plus the footer badge and `--preset` parsing.

**Mutation-verified** (all 7 killed):
- M1: the project file no longer wins.
- M2: `[]` is treated as omitted.
- M3: the pinned copy is ignored.
- M4: the preset's tools beat `--tools`.
- M5: the CLI-path bypass is dropped.
- M6: a branch drops the preset.
- M7: the footer segment is removed.

**Residuals**:
- ~~No preset picker on `/new` yet~~ — resolved in P2: `/new` carries the current preset, and the preset can be toggled until the first message.
- The legacy BT TUI footer doesn't show the preset.
- Resuming a legacy session rewrites its file once to stamp the preset.

---

## P2 — Agent presets: `/presets` manager, toggle until the first message, `/settings` default — ✅ RESOLVED (2026-12-14)

Story 2 of 5. It adds a way to create, edit and use presets without hand-editing JSON. The
session rule is revised at the user's request: a preset can be changed until the first
message is sent, and is locked after that.

**Behaviour**:
- **Toggling before the first message:**
  - `alt+p` (`app.preset.cycle`, rebindable) moves to the next preset. The order is forge,
    bare, then custom presets alphabetically, wrapping around.
  - `/preset <id>` jumps straight to one; the id autocompletes.
  - `/preset` alone shows the current preset, its summary and whether it is locked.
  - Each switch replaces the empty session with a fresh one under the new preset
    (`NewSessionRuntimeOptions.Preset`). Nothing is on disk yet, because sessions only
    flush after the first assistant reply. The editor draft is kept, a notice shows the
    summary, and the footer updates.
- **Locked:** once the session has any message, `alt+p` and `/preset <id>` only show
  `Preset is locked after the first message — /new starts a fresh session`.
- **`/new`:** stays instant and starts under the current session's preset. Startup still
  uses the `--preset` flag, then `defaultPreset`, then `forge`.
- **`/presets` manager:**
  - **List:** `+ New preset` first, then each id with its description and tags (source,
    current, default).
  - **Actions:** *Use now* (shows as locked once the session has messages), *Set as
    default*, *Copy as new…*, and, for custom presets only, *Edit…* and *Delete* (with a
    confirm step). Copying a built-in creates a preset with that built-in as its `base`.
  - **Editor form** (a SettingsList):
    - Id and Description: text inputs.
    - Base: forge/bare.
    - Tools / Skills / Extensions: checklists with an "inherit from base" row.
    - Prompt mode (inherit/append/replace) and Prompt text (multi-line editor).
    - Save to: user/project, then Save.
  - Validation: the id is required, may not contain spaces or slashes, and may not be a
    built-in id.
  - Renaming a preset, or moving it to the other scope, removes the old entry.
- **Checklist meaning:** inherit gives an omitted field (nil). Otherwise the result is an
  explicit list, and an empty list means none (`[]`). Leaving inherit starts from the
  base's value; forge's nil tools start from the default read/bash/edit/write.
- **Candidate items:**
  - Tools: the built-in tool names plus the tools registered in the session.
  - Skills and extensions: `ListPresetCandidates`, which runs the plain package-manager
    resolve with `MissingSourceSkip`, so nothing is installed or loaded. This covers
    ancestor `.agents/skills` dirs, the same as the runtime.
  - Names already in the draft are always listed, so nothing is silently dropped.
- **`/settings`:** a "Default preset" submenu writes `defaultPreset`, and "Manage
  presets…" opens the manager.
- **Header:** the expanded hints list `alt+p`.

**Code**:
- `core/presets.go`: `Source` (builtin/user/project, not persisted); the `id` tag is
  `omitempty`; plus `PresetFilePath`, `SavePreset`/`DeletePreset` (read-modify-write that
  keeps other entries and refuses built-ins), `SortedPresetIDs` and `PresetSummary`.
- `core/presets_candidates.go`.
- `SettingsManager.SetDefaultPreset`.
- `NewSessionRuntimeOptions.Preset`: pinned before the factory runs.
- `interactive/presets.go`: lock, toggle, `/preset` and `/new` options, plus test seams
  `replacePresetFn`/`syncPresetSwitch`.
- `interactive/presets_manager.go` and `interactive/checklist.go`.
- `settings_selector.go` items; `/preset` and `/presets` added to `BuiltinSlashCommands`.

**Pre-existing bug fixed (tui `SettingsList`)**: `activateItem` changed a copy of the item
(`at` returns by value). As a result:
- a cycled value never moved past its second value, since every press emitted the same
  next value;
- submenu picks never showed in the list.

This affected `/settings` (auto-compact, steering/follow-up mode, transport). It now
writes back through `UpdateValue`, which also updates the filtered view.

**Tests**:
- `core/presets_manage_test.go`: save/delete round-trip, sources and paths, summary,
  candidates (missing package skipped and not installed), `SetDefaultPreset` persists, and
  `NewSession` pins.
- `interactive/presets_test.go`: lock, switching while unlocked keeps the draft, locked
  notice, unknown id and show, cycle wrapping, `/new` carry-over, checklist meaning, merging
  draft names, the editor form typed end to end saving to project, built-in id rejection,
  scope move, and the /settings default.
- `tui/components/settingslist_test.go`.

**Mutation-verified** (all 10 killed):
- M1: lock check removed.
- M2: inherit row ignored.
- M3: save drops other entries.
- M4: cycle doesn't wrap.
- M5: `/new` drops the preset.
- M6: draft names not merged.
- M7: `NewSession` doesn't pin.
- M8: no SettingsList write-back.
- M9: scope move keeps the old entry.
- M10: "none" becomes nil. This first survived because `SavePreset` normalises the value;
  the checklist test was tightened to catch it.

**Residuals**:
- No manual run in the real TUI yet. The flows are covered by key-driven tests, not by a
  live terminal.
- The legacy BT TUI has no toggle or manager.
- The candidate lists are computed when the editor opens; installing something while it is
  open needs a reopen.

---

## P3 — Agent presets: `workshop`, shipped guides, `/reload` load errors — ✅ RESOLVED (2026-12-22)

Story 3 of 5. `workshop` is `forge` plus the knowledge needed to extend ycode itself:
describe a tool, command or preset, the agent writes it, you run `/reload`.

**Behaviour**:
- **`workshop` preset:** forge's tools, skills and extensions, with a short appended prompt.
  Listed after `bare` everywhere (`BuiltinPresetIDs` is now the one source of that order),
  and usable as a `base`.
- **Shipped guides:** the new `guides` package embeds `extensions.md`, `presets.md` and four
  example extensions, and writes them to `<agentDir>/guides/` at startup. Only files whose
  content differs are rewritten, so local edits there don't survive.
- **Default prompt, all presets that use it (forge included):** the documentation section
  used to name `README.md`, `docs/` and `examples/` next to the executable, which never
  existed. It now names the shipped guides. If they can't be written, startup shows a
  warning and the section is left out.
- **`/reload`** lists every extension that failed to load, with path and reason. It used to
  print "Resources reloaded" regardless. Startup is still fatal on a broken extension;
  `--no-extensions` is the way back in.
- The pinned preset refers to the documentation section by name, so no machine path is
  stored in the session header.

**Tests**:
- `guides/guides_test.go`: `Ensure` writes, repairs, leaves unchanged files alone; each
  example runs in the real JS host; the method tables in `extensions.md` must equal the
  live `pi` and `ctx.ui` objects, so adding or removing a method without documenting it fails.
- `core/system_prompt_guides_test.go`, `core/presets_test.go`, `cmd/ycode/presets_test.go`,
  `interactive/reload_test.go`, `interactive/presets_test.go`.
- `e2e/workshop_test.go`: the real binary with `--preset workshop` and the examples as
  project extensions; the gate blocks a real `rm -rf`, and `pi.sendMessage` reaches the
  provider.
- 12 mutants, all killed (the manager's Base row survived at first and got a test).

**Residuals — extension host gaps found while writing the guide** (it documents them as limits):
- ~~Async tools and handlers, ignored handler return values, the `message_end` panic and the
  `pi.sendUserMessage` deadlock~~: fixed, see X1 below.
- `session_shutdown` and `user_bash` never reach handlers; `session_before_tree` and
  `session_tree` are never emitted; `registerShortcut` and `registerMessageRenderer` are
  accepted but never used.
- The login help still points to `providers.md` and `models.md`, which don't exist.

---

## X1 — JS extension host: async functions and handler return values — ✅ RESOLVED (2026-12-22)

Extensions written the way pi's are, with `async` functions and values returned from handlers,
used to fail silently. They now behave as in pi.

**Behaviour**:
- **Async tools:** `execute` is awaited and a rejection becomes a tool error with the bare
  message. An abort ends the wait at once and the late result is dropped.
- **Async event handlers** are awaited until they settle or the run is aborted. A `tool_call`
  handler can block after `await ctx.ui.confirm(...)`. A handler that throws or rejects now
  **blocks** the call; it used to be reported and let through.
- **Return values** count for `input`, `before_agent_start`, `context`, `tool_result`,
  `message_end`, `before_provider_request` and `resources_discover`. `user_bash` results are
  read too, but the event is still never emitted.
- `message_end` replacements reach the event, the next request, agent state and the session
  file. `before_agent_start` system prompts last one prompt.
- A returned message that can't be read is reported and the original is kept.
- `pi.sendUserMessage` returns at once and its turn runs in the background. Print mode waits
  for that turn.
- Commands are still not awaited, but a late rejection is now reported.
- `/reload` and session replacement stop the old extensions' `setInterval`s.

**How**:
- `extensions/js_async.go`: `__piStart` attaches `.then` handlers and always completes with a
  string (F2's QJS_Eval gotcha); Go waits with `j.mu` released. Timers are Go-backed, because
  the engine's own `setTimeout` held the lock for the whole delay.
- `runner.go`: `handlerResult[T]` reads a Go struct or a JS object.
- `core/extension_messages.go`: messages to and from JS. The session file format is unchanged.
- `agent-sdk`: `OnMessageEnd`, called just before `message_end` goes out. The hook runs on the
  session's event queue, so handlers see events in order.
- `llm/providers`: every simple-options path forwards `OnPayload`.

**Tests**:
- `extensions/js_async_test.go`, `extensions/runner_results_test.go`,
  `core/extension_messages_test.go`, `agent-sdk/message_end_hook_test.go`,
  `providers/on_payload_test.go`.
- `e2e/async_extension_test.go`: the real binary, over RPC and in print mode.
- 37 mutants, all killed with `-count=3`. One survived at first and exposed a branch that did
  nothing (removed); another needed a test for images that arrive as maps.

**Residuals**:
- The openai-completions, openai-responses and anthropic simple-options builders drop `Context`,
  `TimeoutMs` and `MaxRetries`. So a run aborted during a tool call still sends one more
  provider request (seen in e2e with openai-completions).
- A `message_end` handler that never settles for a message finished after the abort holds the
  run for good, as in pi.
- Handlers get a copy of the event, so pi's in-place edits (`event.input.x = ...`) do nothing.
- `pi.sendMessage({ customType, content })` stores the whole object as the content, so the
  model gets an empty message. The string form works.
- `after_provider_response` is never delivered; `turn_end` lacks pi's `toolResults`.
- The agent loop leaves steering messages out of its returned messages and `agent_end`; pi
  includes them (agent-loop.ts:187).
- `Agent.Subscribe`'s unsubscribe function never removes the listener.

---

## Working agreements (unchanged from the audit)

One story per turn, triggered by the user; EnterPlanMode approval before code; read the TS
reference at source, never trust summaries (this file included); mutation-verify every fix
(re-run mutations in isolation when one panics; `-count=3` because `-race` is broken
machine-wide); repair the harness PATH + absolute go/git paths when they arrive corrupted;
the user runs every git command; never read or print `C:\Users\ASUS\.ycode\agent\models.json`
or `auth.json` (real credentials live there — the repo itself is verified key-free).
