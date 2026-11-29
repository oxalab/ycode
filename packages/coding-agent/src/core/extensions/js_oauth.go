package extensions

// js_oauth.go — the Go half of the bridged-oauth reverse-invocation contract
// (F3). TS lets an extension register a provider whose `oauth` object carries
// the login flow (model-registry.ts:857-864 → auth-storage.ts:379-387): the
// login fn runs for minutes (browser + user interaction) while the host
// provides the UI callbacks. Go cannot park the JS thread for that (j.mu
// would freeze every handler and emit) and cannot invoke JS from a goroutine
// (qjs non-reentrancy), so the flow is driven by the contract installed by
// the "oauth.js" bootstrap eval:
//
//   BeginOAuthLogin  — one short fresh Eval fires the pinned login fn with
//                      the __piMakeLoginCallbacks(callId) object (only the
//                      fn's synchronous prefix runs; its awaits pend as
//                      promises; the eval's completion value is a string).
//   NotifyCh         — the fn's onAuth/onPrompt/onProgress/... events, as
//                      they happen (the Go caller routes them to the real
//                      UI callbacks — the login dialog — and settles each
//                      blocking one with SettleOAuthWait when answered).
//   SettleOAuthWait  — a fresh Eval (the completeAction shape) resolves the
//                      next pending wait promise; the settle eval's job pump
//                      runs the login fn's continuation.
//   DoneCh           — the fn's promise settled (credentials JSON, or an
//                      error message) via the .then → __piCallDone bridge.
//
// The runtime stays idle (and fully usable) for the whole flow. The login
// fn's `callbacks.signal` is a live F4 signal facade over the caller's
// cancel ctx, so the flow is abortable and `signal.aborted` reads live.

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/fastschema/qjs"
	"ycode/packages/llm/src/utils/oauth"
)

// OAuthCallNotify is one flow event reported by the JS login fn: Kind is
// "auth" | "progress" | "prompt" | "select" | "manual"; Payload is the JSON
// the shim stringified (the onAuth info, the prompt, the progress message).
type OAuthCallNotify struct {
	CallID  int64
	Kind    string
	Payload string
}

// OAuthCallResult is the pinned fn's final settlement: OK true → Payload is
// the JSON.stringify'd result (credentials); OK false → Payload is the plain
// error message (NOT JSON — the JS err.message crosses verbatim, the same
// rule as the F1 action bridge's rejection messages).
type OAuthCallResult struct {
	CallID  int64
	OK      bool
	Payload string
}

// OAuthCall is one in-flight bridged login/refresh. NotifyCh is buffered and
// sends are non-blocking (the __piSubmitAction contract: a Go callback must
// never block) — notifies are human-paced, so the 64-slot buffer cannot
// realistically overflow; an overflow drops the event and the flow stalls
// until cancelled rather than deadlocking the runtime. DoneCh is buffered 1
// (delivered exactly once).
type OAuthCall struct {
	CallID   int64
	NotifyCh chan OAuthCallNotify
	DoneCh   chan OAuthCallResult
}

// pendingOAuthCall is the Go-side registry entry for one begin'ed call.
type pendingOAuthCall struct {
	call      *OAuthCall
	delivered bool
}

// beginOAuthCall registers a pending call under pendingOAuthCallsMu.
func (j *JSRuntime) beginOAuthCall() *OAuthCall {
	j.pendingOAuthCallsMu.Lock()
	j.nextOAuthCallID++
	call := &OAuthCall{
		CallID:   j.nextOAuthCallID,
		NotifyCh: make(chan OAuthCallNotify, 64),
		DoneCh:   make(chan OAuthCallResult, 1),
	}
	if j.pendingOAuthCalls == nil {
		j.pendingOAuthCalls = make(map[int64]*pendingOAuthCall)
	}
	j.pendingOAuthCalls[call.CallID] = &pendingOAuthCall{call: call}
	j.pendingOAuthCallsMu.Unlock()
	return call
}

// notifyOAuthCall routes a __piLoginNotify event to the call's NotifyCh.
// Safe from inside a qjs Go-callback (never blocks on j.mu).
func (j *JSRuntime) notifyOAuthCall(callID int64, kind, payload string) {
	j.pendingOAuthCallsMu.Lock()
	pc := j.pendingOAuthCalls[callID]
	j.pendingOAuthCallsMu.Unlock()
	if pc == nil {
		return // already settled
	}
	select {
	case pc.call.NotifyCh <- OAuthCallNotify{CallID: callID, Kind: kind, Payload: payload}:
	default:
		// Buffer overflow — human-paced events cannot realistically hit 64.
		// Drop (never block the runtime); the flow stalls until cancelled.
	}
}

// finishOAuthCall delivers the final settlement exactly once and removes the
// registry entry. Safe from inside a qjs Go-callback.
func (j *JSRuntime) finishOAuthCall(callID int64, ok bool, payload string) {
	j.pendingOAuthCallsMu.Lock()
	pc := j.pendingOAuthCalls[callID]
	if pc != nil {
		delete(j.pendingOAuthCalls, callID)
	}
	j.pendingOAuthCallsMu.Unlock()
	if pc == nil || pc.delivered {
		return
	}
	pc.delivered = true
	select {
	case pc.call.DoneCh <- OAuthCallResult{CallID: callID, OK: ok, Payload: payload}:
	default:
	}
}

// abortPendingOAuthCalls delivers a failure to every still-pending call —
// Close uses it so no caller blocks forever on DoneCh after the runtime dies.
func (j *JSRuntime) abortPendingOAuthCalls(reason string) {
	j.pendingOAuthCallsMu.Lock()
	pending := make([]*pendingOAuthCall, 0, len(j.pendingOAuthCalls))
	for _, pc := range j.pendingOAuthCalls {
		pending = append(pending, pc)
	}
	j.pendingOAuthCalls = nil
	j.pendingOAuthCallsMu.Unlock()
	for _, pc := range pending {
		if pc.delivered {
			continue
		}
		pc.delivered = true
		select {
		case pc.call.DoneCh <- OAuthCallResult{OK: false, Payload: reason}:
		default:
		}
	}
}

// beginOAuthEval runs one short eval under j.mu to fire the pinned fn (or
// settle a wait). A dead/poisoned runtime fails every still-pending call
// instead of leaving the caller blocked.
func (j *JSRuntime) beginOAuthEval(name, expr string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.rt == nil || j.poisoned {
		return errPoisonedRuntime
	}
	return j.safeCall(func() error {
		v, err := j.ctx.Eval(name, qjs.Code(expr), qjs.TypeGlobal())
		if v != nil {
			v.Free()
		}
		return err
	})
}

// failOAuthCall delivers a failure to ONE call (an eval error on a single
// begin must not fail unrelated in-flight calls; Close's abort handles the
// runtime-wide case).
func (j *JSRuntime) failOAuthCall(callID int64, reason string) {
	j.pendingOAuthCallsMu.Lock()
	pc := j.pendingOAuthCalls[callID]
	if pc != nil {
		delete(j.pendingOAuthCalls, callID)
	}
	j.pendingOAuthCallsMu.Unlock()
	if pc == nil || pc.delivered {
		return
	}
	pc.delivered = true
	select {
	case pc.call.DoneCh <- OAuthCallResult{CallID: callID, OK: false, Payload: reason}:
	default:
	}
}

// BeginOAuthLogin fires the pinned login fn with the bridged callbacks
// (signal = signalFacade, a live F4 facade over the caller's cancel ctx, or
// nil). The eval returns immediately; collect the flow via NotifyCh and the
// final result via DoneCh. The call ID is runtime-generated (the registry
// owns the sequence).
func (j *JSRuntime) BeginOAuthLogin(loginHandle int64, signalFacade *qjs.Value) *OAuthCall {
	call := j.beginOAuthCall()
	j.mu.Lock()
	if j.rt == nil || j.poisoned {
		j.mu.Unlock()
		j.failOAuthCall(call.CallID, errPoisonedRuntime.Error())
		return call
	}
	g := j.ctx.Global()
	if signalFacade != nil {
		setPropertyNoLeak(g, "__oauth_signal", signalFacade) // consumes the facade's ref
	} else {
		setPropertyNoLeak(g, "__oauth_signal", j.ctx.NewUndefined())
	}
	_ = j.safeCall(func() error {
		v, err := j.ctx.Eval("begin-oauth.js", qjs.Code(fmt.Sprintf(`globalThis.__piBeginCall(%d, %d, null); "began";`, call.CallID, loginHandle)), qjs.TypeGlobal())
		if v != nil {
			v.Free()
		}
		return err
	})
	j.mu.Unlock()
	return call
}

// BeginOAuthRefresh fires the pinned refreshToken fn with the credentials
// JSON. TS's refreshToken(credentials) takes no callbacks — nothing flows
// through NotifyCh; the result arrives on DoneCh.
func (j *JSRuntime) BeginOAuthRefresh(refreshHandle int64, credsJSON string) *OAuthCall {
	call := j.beginOAuthCall()
	err := j.beginOAuthEval("begin-oauth-refresh.js", fmt.Sprintf(`globalThis.__piBeginCall(%d, %d, %s); "began";`, call.CallID, refreshHandle, mustJSONString(credsJSON)))
	if err != nil {
		j.failOAuthCall(call.CallID, err.Error())
	}
	return call
}

// SettleOAuthWait resolves (ok) or rejects (!ok) the next pending wait
// promise for the call with the RAW answer string (every TS wait resolves a
// string: the typed answer, the pasted URL, the option id; a rejection
// carries it as the error message) — the completeAction shape: a fresh Eval
// whose job pump runs the login fn's continuation. The cancel path is
// SettleOAuthWait(callID, false, "Login cancelled").
func (j *JSRuntime) SettleOAuthWait(callID int64, ok bool, value string) error {
	return j.beginOAuthEval("settle-oauth.js", fmt.Sprintf(`globalThis.__piSettleWait(%d, %v, %s); "settled";`, callID, ok, mustJSONString(value)))
}

// CancelOAuthWait rejects the next pending wait — the dialog-cancel path
// (TS: manualCodeReject(new Error("Login cancelled")); the login fn's await
// observes the rejection).
func (j *JSRuntime) CancelOAuthWait(callID int64) error {
	return j.SettleOAuthWait(callID, false, "Login cancelled")
}

// SignalFacade builds a live F4 abort-signal facade over ctx — the bridged
// login's callbacks.signal (TS passes dialog.signal; abort listeners fire
// via the F4 watcher, aborted reads are live). nil for a dead runtime.
// The returned value holds one reference — BeginOAuthLogin consumes it.
func (j *JSRuntime) SignalFacade(ctx context.Context) *qjs.Value {
	return j.buildJSSignal(ctx)
}

// CallOAuthGetApiKey invokes the pinned getApiKey fn (TS
// getApiKey(credentials): string — synchronous) with the credentials JSON
// and returns the string key. Locks j.mu internally; called at stream time
// (ordinary lock contention). "" on any failure (the auth layer treats an
// empty key as unconfigured, TS parity for a missing fn).
func (j *JSRuntime) CallOAuthGetApiKey(handle int64, credsJSON string) string {
	if handle == 0 {
		return ""
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.rt == nil || j.poisoned {
		return ""
	}
	var out string
	_ = j.safeCall(func() error {
		// credsJSON rides UNQUOTED — fireJSON embeds the args JSON as a JS
		// literal, so the object literal arrives as a real object (the TS
		// getApiKey(credentials) contract). mustJSONString here would hand
		// the fn a string.
		v, err := j.fireJSON(handle, "["+credsJSON+"]")
		if err != nil {
			return err
		}
		if s, ok := v.(string); ok {
			out = s
		}
		return nil
	})
	return out
}

// CallOAuthModifyModels invokes the pinned modifyModels fn (TS
// modifyModels(models, credentials): Model[] — synchronous) with the models
// and credentials JSON, returning the (possibly rewritten) models JSON. The
// caller re-parses into the model slice; on any failure returns an error and
// the adapter falls back to identity (TS: modifyModels is optional).
func (j *JSRuntime) CallOAuthModifyModels(handle int64, modelsJSON, credsJSON string) (string, error) {
	if handle == 0 {
		return "", fmt.Errorf("no modifyModels hook")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.rt == nil || j.poisoned {
		return "", errPoisonedRuntime
	}
	var out string
	err := j.safeCall(func() error {
		// Both args ride UNQUOTED — see CallOAuthGetApiKey (the TS
		// modifyModels(models, credentials) contract: real objects).
		argsJSON := "[" + modelsJSON + ", " + credsJSON + "]"
		v, err := j.fireJSON(handle, argsJSON)
		if err != nil {
			return err
		}
		if s, ok := v.(string); ok {
			out = s
			return nil
		}
		return fmt.Errorf("modifyModels did not return a value")
	})
	if err != nil {
		return "", err
	}
	return out, nil
}

// ParseOAuthCredentialsJSON converts a bridged result payload (the login
// fn's returned object, JSON-stringified by the .then bridge) into the llm
// OAuthCredentials shape: refresh/access/expires by key, every other key
// into Extra (TS OAuthCredentials carries [key: string]: unknown, and
// authStorage.login spreads the whole object — extra keys persist).
func ParseOAuthCredentialsJSON(payload string) (oauth.OAuthCredentials, error) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		return oauth.OAuthCredentials{}, fmt.Errorf("parse bridged oauth credentials: %w", err)
	}
	creds := oauth.OAuthCredentials{Extra: map[string]any{}}
	if v, ok := raw["refresh"].(string); ok {
		creds.Refresh = v
	}
	if v, ok := raw["access"].(string); ok {
		creds.Access = v
	}
	if v, ok := raw["expires"].(float64); ok {
		creds.Expires = int64(v)
	}
	for k, v := range raw {
		if k == "refresh" || k == "access" || k == "expires" {
			continue
		}
		creds.Extra[k] = v
	}
	return creds, nil
}

// OAuthCredentialsJSON marshals llm credentials back to the JS object shape
// (refreshToken's input; Extra keys round-trip).
func OAuthCredentialsJSON(creds oauth.OAuthCredentials) (string, error) {
	obj := map[string]any{
		"refresh": creds.Refresh,
		"access":  creds.Access,
		"expires": creds.Expires,
	}
	for k, v := range creds.Extra {
		obj[k] = v
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
