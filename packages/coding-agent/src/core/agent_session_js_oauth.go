package ycode

// agent_session_js_oauth.go — the F3 bridged-oauth choreography: core-side
// OAuthProviderConfig funcs that drive a JS extension's login functions
// through the extensions runtime's reverse-invocation contract
// (extensions/js_oauth.go). TS parity: authStorage.login awaits
// provider.login(callbacks) for minutes while the dialog provides the UI
// (auth-storage.ts:379-387 + interactive-mode.ts:4720-4760); the Go dialog
// already blocks in OnPrompt/OnManualCodeInput with ctx-cancellation, so the
// pump goroutine below blocks WITH it — the JS thread never parks for the
// flow's duration.

import (
	"context"
	"encoding/json"
	"fmt"

	"ycode/packages/coding-agent/src/core/extensions"
	llm "ycode/packages/llm/src"
	"ycode/packages/llm/src/utils/oauth"
)

// extensionJSRuntime resolves the extensions runtime late-bound (session
// rebuilds keep it current) — the same accessor pattern as the F1
// SetToolCtxProvider wiring. nil when no JS extensions were loaded.
func (s *AgentSession) extensionJSRuntime() *extensions.JSRuntime {
	if s.resourceLoader == nil {
		return nil
	}
	extResult := s.resourceLoader.GetExtensions()
	if extResult == nil {
		return nil
	}
	jr, _ := extResult.JSRuntime.(*extensions.JSRuntime)
	return jr
}

// providerConfigToRegistryInput converts a JS ProviderConfig into the
// model-registry input, converting pinned *JSOAuthHandles into the delegating
// OAuthProviderConfig when jr is available. The SHARED conversion for both
// pending-registration drain paths — the services-level drain (which the real
// binary hits first, agent_session_services.go) and the session's bind-time
// providerActions flush: the services drain runs before a session exists, so
// it must be oauth-aware too or bridged providers fail validation
// ("apiKey or oauth is required" — the E1 live-binary finding; the in-process
// F3 tests only drove the bind flush and never saw it).
func providerConfigToRegistryInput(config *extensions.ProviderConfig, jr *extensions.JSRuntime) *ProviderConfigInput {
	input := providerConfigToInput(config)
	if h, ok := config.OAuth.(*extensions.JSOAuthHandles); ok && jr != nil {
		input.OAuth = bridgedOAuthConfig(h.ProviderID, h, jr)
	}
	return input
}

// bridgedOAuthConfig converts a JS provider config's pinned oauth handles
// into the model-registry OAuthProviderConfig whose funcs delegate to the
// runtime. nil handles → nil (no oauth).
func bridgedOAuthConfig(providerName string, h *extensions.JSOAuthHandles, jr *extensions.JSRuntime) *OAuthProviderConfig {
	if h == nil {
		return nil
	}
	name := h.Name
	if name == "" {
		name = providerName
	}
	return &OAuthProviderConfig{
		Name:               name,
		UsesCallbackServer: h.UsesCallbackServer,
		Login:              bridgedOAuthLogin(jr, h),
		RefreshTokens:      bridgedOAuthRefresh(jr, h),
		GetApiKey:          bridgedOAuthGetApiKey(jr, h),
		ModifyModels:       bridgedOAuthModifyModels(jr, h),
	}
}

// bridgedOAuthLogin drives one login flow: fire the pinned login fn (a short
// fresh Eval — only its synchronous prefix runs), pump its flow events to
// the caller's OAuthLoginCallbacks (the login dialog), settling each
// blocking wait with the user's answer, and collect the eventual credentials
// from the fn's promise settlement. The dialog's OnPrompt blocks for the
// user (minutes) — the pump blocks WITH it; the runtime stays idle.
func bridgedOAuthLogin(jr *extensions.JSRuntime, h *extensions.JSOAuthHandles) func(ctx context.Context, callbacks oauth.OAuthLoginCallbacks) (*oauth.OAuthCredentials, error) {
	return func(ctx context.Context, callbacks oauth.OAuthLoginCallbacks) (*oauth.OAuthCredentials, error) {
		if jr == nil || h == nil || h.LoginHandle == 0 {
			return nil, fmt.Errorf("provider %s: no runtime available for the bridged login", h.ProviderID)
		}
		call := jr.BeginOAuthLogin(h.LoginHandle, jr.SignalFacade(ctx))

		// Escape (dialog cancel): reject the next pending wait — the TS
		// manualCodeReject("Login cancelled") observable. If no wait is
		// pending the fn keeps running until its next await, whose callback
		// returns ctx.Err() (the dialog's select) and settles as a rejection.
		stopPump := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				_ = jr.CancelOAuthWait(call.CallID)
			case <-stopPump:
			}
		}()

		// Flow-event pump: routes notifies to the real callbacks. Blocking
		// callbacks (OnPrompt/OnManualCodeInput) hold this goroutine — by
		// design; the runtime is never touched while blocked. Notifies that
		// arrive after the final settlement are dropped (the registry entry
		// is gone — notifyOAuthCall discards them), so the pump can exit at
		// its leisure after Done.
		go func() {
			for {
				select {
				case n := <-call.NotifyCh:
					bridgedOAuthHandleNotify(jr, call.CallID, n, callbacks)
				case <-stopPump:
					return
				}
			}
		}()

		res := <-call.DoneCh
		close(stopPump)
		if !res.OK {
			return nil, fmt.Errorf("%s", res.Payload)
		}
		creds, err := extensions.ParseOAuthCredentialsJSON(res.Payload)
		if err != nil {
			return nil, err
		}
		return &creds, nil
	}
}

// bridgedOAuthHandleNotify routes one flow event to the caller's callbacks.
// prompt/manual answers settle the JS wait; errors settle as rejections (the
// login fn's await observes them — TS's dialog rejects identically).
func bridgedOAuthHandleNotify(jr *extensions.JSRuntime, callID int64, n extensions.OAuthCallNotify, callbacks oauth.OAuthLoginCallbacks) {
	switch n.Kind {
	case "auth":
		if callbacks.OnAuth == nil {
			return
		}
		var info oauth.OAuthAuthInfo
		if err := json.Unmarshal([]byte(n.Payload), &info); err != nil {
			info = oauth.OAuthAuthInfo{}
		}
		callbacks.OnAuth(info)
	case "progress":
		if callbacks.OnProgress == nil {
			return
		}
		var p struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal([]byte(n.Payload), &p)
		callbacks.OnProgress(p.Message)
	case "prompt":
		var p oauth.OAuthPrompt
		_ = json.Unmarshal([]byte(n.Payload), &p)
		if callbacks.OnPrompt == nil {
			_ = jr.SettleOAuthWait(callID, false, "prompts are not available in this mode")
			return
		}
		ans, err := callbacks.OnPrompt(p)
		settleOAuthAnswer(jr, callID, ans, err)
	case "manual":
		if callbacks.OnManualCodeInput == nil {
			_ = jr.SettleOAuthWait(callID, false, "manual code input is not available in this mode")
			return
		}
		ans, err := callbacks.OnManualCodeInput()
		settleOAuthAnswer(jr, callID, ans, err)
	case "select":
		// Go's OAuthLoginCallbacks has no OnSelect and the dialog has no
		// mid-login selector UI (TS builtins never call it). Settling as a
		// rejection is the honest observable; a future select UI would
		// resolve the pending wait with the chosen option id.
		_ = jr.SettleOAuthWait(callID, false, "onSelect is not supported in this build")
	}
}

func settleOAuthAnswer(jr *extensions.JSRuntime, callID int64, answer string, err error) {
	if err != nil {
		_ = jr.SettleOAuthWait(callID, false, err.Error())
		return
	}
	_ = jr.SettleOAuthWait(callID, true, answer)
}

// bridgedOAuthRefresh drives refreshToken(credentials) — no callbacks (TS
// contract), so the flow needs no pump; the fn's promise settles on DoneCh.
func bridgedOAuthRefresh(jr *extensions.JSRuntime, h *extensions.JSOAuthHandles) func(ctx context.Context, creds oauth.OAuthCredentials) (*oauth.OAuthCredentials, error) {
	return func(ctx context.Context, creds oauth.OAuthCredentials) (*oauth.OAuthCredentials, error) {
		if jr == nil || h == nil || h.RefreshHandle == 0 {
			return nil, fmt.Errorf("provider %s: no runtime or refreshToken implementation available", h.ProviderID)
		}
		credsJSON, err := extensions.OAuthCredentialsJSON(creds)
		if err != nil {
			return nil, fmt.Errorf("marshal credentials for bridged refresh: %w", err)
		}
		call := jr.BeginOAuthRefresh(h.RefreshHandle, credsJSON)
		res := <-call.DoneCh
		if !res.OK {
			return nil, fmt.Errorf("%s", res.Payload)
		}
		parsed, err := extensions.ParseOAuthCredentialsJSON(res.Payload)
		if err != nil {
			return nil, err
		}
		return &parsed, nil
	}
}

// bridgedOAuthGetApiKey calls the pinned sync getApiKey fn (stream-time;
// ordinary j.mu contention like any emit). "" on any failure — the auth
// layer treats an empty key as unconfigured.
func bridgedOAuthGetApiKey(jr *extensions.JSRuntime, h *extensions.JSOAuthHandles) func(creds oauth.OAuthCredentials) string {
	return func(creds oauth.OAuthCredentials) string {
		if jr == nil || h == nil || h.GetApiKeyHandle == 0 {
			return ""
		}
		credsJSON, err := extensions.OAuthCredentialsJSON(creds)
		if err != nil {
			return ""
		}
		return jr.CallOAuthGetApiKey(h.GetApiKeyHandle, credsJSON)
	}
}

// bridgedOAuthModifyModels calls the pinned optional modifyModels hook; the
// models round-trip as JSON. Any failure → nil (the adapter's identity
// fallback — TS: modifyModels is optional).
func bridgedOAuthModifyModels(jr *extensions.JSRuntime, h *extensions.JSOAuthHandles) func(models []*llm.Model[llm.Api], creds AuthCredential) []*llm.Model[llm.Api] {
	return func(models []*llm.Model[llm.Api], creds AuthCredential) []*llm.Model[llm.Api] {
		if jr == nil || h == nil || h.ModifyModelsHandle == 0 || len(models) == 0 {
			return nil
		}
		modelsJSON, err := json.Marshal(models)
		if err != nil {
			return nil
		}
		oauthCreds := oauth.OAuthCredentials{Refresh: creds.Refresh, Access: creds.Access, Expires: creds.Expires, Extra: creds.Extra}
		credsJSON, err := extensions.OAuthCredentialsJSON(oauthCreds)
		if err != nil {
			return nil
		}
		outJSON, err := jr.CallOAuthModifyModels(h.ModifyModelsHandle, string(modelsJSON), credsJSON)
		if err != nil {
			return nil
		}
		var out []*llm.Model[llm.Api]
		if err := json.Unmarshal([]byte(outJSON), &out); err != nil {
			return nil
		}
		return out
	}
}
