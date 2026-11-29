package ycode

// Story 42 (C16 — JS runner context): bindExtensionCore must bind ALL nine
// ctx.* actions (production previously bound only IsIdle + Shutdown, so even
// event handlers got no model/usage/systemPrompt/abort), flush pending
// provider registrations through real providerActions (the old empty struct
// silently dropped them), and thread the real tool-call ID into def.Execute.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	sdk "ycode/packages/agent-sdk/src"
	"ycode/packages/coding-agent/src/core/extensions"
	"ycode/packages/coding-agent/src/core/tools"
	llm "ycode/packages/llm/src"
	"ycode/packages/llm/src/utils/oauth"
)

// bindCoreTestSession builds a minimal session + runner with bindExtensionCore
// applied (the production wiring point). A real SessionManager backs
// GetContextUsage's branch math.
func bindCoreTestSession(t *testing.T, model llm.Model[llm.Api]) (*AgentSession, *extensions.ExtensionRunner) {
	t.Helper()
	agent := sdk.NewAgent(sdk.AgentOptions{
		InititalState: &sdk.PartialAgentState{Model: &model},
	})
	s := &AgentSession{
		Agent:          agent,
		SessionManager: NewSessionManager("/proj", filepath.Join(t.TempDir(), "sessions")),
	}
	runner := extensions.NewExtensionRunner(nil, extensions.CreateExtensionRuntime(), "/proj", nil, nil)
	s.extensionRunner = runner
	s.bindExtensionCore(runner)
	return s, runner
}

func TestBindExtensionCoreBindsAllContextActions(t *testing.T) {
	model := llm.Model[llm.Api]{ID: "m1", Provider: "p", Api: llm.OpenAIResponses, ContextWindow: 1000}
	s, runner := bindCoreTestSession(t, model)

	ctx := runner.CreateContext()

	// GetModel: previously dead code returned nil unconditionally — ctx.model
	// was always absent. Now the session's model flows through.
	if m, ok := ctx["model"].(llm.Model[llm.Api]); !ok || m.ID != "m1" {
		t.Errorf("model = %v (%T), want m1", ctx["model"], ctx["model"])
	}
	// GetSignal: idle session → nil (the constructor default), non-nil type assert.
	if sig, ok := ctx["signal"].(context.Context); ok && sig != nil {
		t.Errorf("signal = %v, want nil while idle", sig)
	}
	// IsIdle: not streaming → true.
	if v, ok := ctx["isIdle"].(bool); !ok || !v {
		t.Errorf("isIdle = %v, want true", ctx["isIdle"])
	}
	// HasPendingMessages: empty queues → false.
	if v, ok := ctx["hasPendingMessages"].(bool); !ok || v {
		t.Errorf("hasPendingMessages = %v, want false", ctx["hasPendingMessages"])
	}
	// GetContextUsage routes to s.GetContextUsage (real SessionManager math).
	getCU, ok := ctx["getContextUsage"].(func() *extensions.ContextUsage)
	if !ok {
		t.Fatalf("getContextUsage = %T, want func", ctx["getContextUsage"])
	}
	if cu := getCU(); cu == nil || cu.ContextWindow != 1000 {
		t.Errorf("getContextUsage() = %+v, want ContextWindow 1000", cu)
	}
	// GetSystemPrompt routes to s.GetSystemPrompt (empty here, but non-nil).
	getSP, ok := ctx["getSystemPrompt"].(func() string)
	if !ok {
		t.Fatalf("getSystemPrompt = %T, want func", ctx["getSystemPrompt"])
	}
	if sp := getSP(); sp != "" {
		t.Errorf("getSystemPrompt() = %q, want empty", sp)
	}
	// Abort routes to s.Abort() — nil-safe on a minimal session; must not panic.
	abort, ok := ctx["abort"].(func())
	if !ok {
		t.Fatalf("abort = %T, want func", ctx["abort"])
	}
	abort()
	// Compact is bound (fire-and-forget goroutine) — assert non-nil; invoking it
	// would start a real compaction, which the session-level wiring pins by type.
	if _, ok := ctx["compact"].(func(*extensions.CompactOptions) error); !ok {
		t.Fatalf("compact = %T, want func", ctx["compact"])
	}
	_ = s
}

// The old bindExtensionCore passed an EMPTY providerActions struct: queued
// pi.registerProvider calls were silently dropped at bind time. With real
// actions, a pre-bind registration must land in the model registry.
func TestBindExtensionCoreFlushesPendingProviderRegistrations(t *testing.T) {
	dir := t.TempDir()
	registry := NewModelRegistry(NewAuthStorage(filepath.Join(dir, "auth.json")), filepath.Join(dir, "models.json"))
	agent := sdk.NewAgent(sdk.AgentOptions{})
	s := &AgentSession{Agent: agent, modelRegistry: registry}

	rt := extensions.CreateExtensionRuntime()
	rt.PendingProviderRegistrations = append(rt.PendingProviderRegistrations, extensions.ProviderRegistration{
		Name: "acme",
		Config: &extensions.ProviderConfig{
			Name:    "Acme",
			BaseURL: "https://api.acme.com/v1",
			ApiKey:  "sk-test",
			Api:     "openai-completions",
			Models: []*extensions.ProviderModelConfig{
				{ID: "m1", ContextWindow: 4096},
			},
		},
	})
	runner := extensions.NewExtensionRunner(nil, rt, "/proj", nil, registry)
	s.extensionRunner = runner
	s.bindExtensionCore(runner)

	if registry.Find("acme", "m1") == nil {
		t.Fatal("acme/m1 not in registry after bind — pending provider registration was dropped")
	}
}

// buildAgentToolFromDefinition must thread the real tool-call ID through the
// signal context so the JS bridge can pass it as execute's first argument.
func TestBuildAgentToolFromDefinitionThreadsToolCallID(t *testing.T) {
	calledID := ""
	def := extensions.ToolDefinition{
		Name: "probe",
		Execute: func(ctx context.Context, args json.RawMessage) (any, error) {
			calledID = extensions.ToolCallIDFromContext(ctx)
			return &tools.ToolExecuteResult{Content: []llm.ContentBlock{&llm.TextContent{Type: "text", Text: "ok"}}}, nil
		},
	}
	tool := buildAgentToolFromDefinition("probe", ToolDefinitionEntry{Definition: def}, nil)

	res, err := tool.Execute("call-77", map[string]any{}, context.Background(), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if calledID != "call-77" {
		t.Errorf("def.Execute saw toolCallID %q, want call-77", calledID)
	}
	tc, ok := res.Content[0].(*llm.TextContent)
	if !ok || tc.Text != "ok" {
		t.Fatalf("result = %v", res.Content)
	}
}

// --- F3: the bridged oauth provider end-to-end ---

// stubResourceLoader is a minimal ResourceLoader fake whose GetExtensions
// returns a real LoadExtensions result (a real JSRuntime with the extension
// loaded and its provider registered).
type stubResourceLoader struct {
	ext *extensions.LoadExtensionsResult
}

func (l *stubResourceLoader) GetExtensions() *extensions.LoadExtensionsResult { return l.ext }
func (l *stubResourceLoader) GetSkills() *LoadSkillsResult                    { return nil }
func (l *stubResourceLoader) GetPrompts() *PromptLoadResult                   { return nil }
func (l *stubResourceLoader) GetThemes() *ThemeLoadResult                     { return nil }
func (l *stubResourceLoader) GetAgentsFiles() *AgentsFilesResult              { return nil }
func (l *stubResourceLoader) GetSystemPrompt() string                         { return "" }
func (l *stubResourceLoader) GetAppendSystemPrompt() []string                 { return nil }
func (l *stubResourceLoader) ExtendResources(paths ResourceExtensionPaths)    {}
func (l *stubResourceLoader) Reload() error                                   { return nil }

var _ ResourceLoader = (*stubResourceLoader)(nil)

// The F3 end-to-end chain: a JS extension registers a provider with an oauth
// login flow → the flush converts the pinned handles into a delegating
// OAuthProviderConfig → the adapter lands in the oauth registry (the old
// RegisterOAuthProvider(id) call would have DELETED the entry — the trap) →
// AuthStorage.Login drives the JS login through the dialog-shaped callbacks →
// credentials stored → GetApiKey (JS getApiKey) → expired-token refresh (JS
// refreshToken).
func TestBridgedOAuthProviderEndToEnd(t *testing.T) {
	dir := t.TempDir()
	// 1. Load the extension fixture (the extensions-package oauthFixtureJS
	// shape, duplicated here so the core test stands alone).
	extPath := filepath.Join(dir, "oauth-ext.ts")
	if err := os.WriteFile(extPath, []byte(`module.exports = function (pi) {
		pi.registerProvider("test-oauth", {
			baseUrl: "https://test.example.com",
			api: "openai-completions",
			models: [{
				id: "test-model", name: "Test Model", reasoning: false,
				input: ["text"],
				cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
				contextWindow: 1000, maxTokens: 100
			}],
			oauth: {
				name: "Test OAuth",
				usesCallbackServer: true,
				async login(callbacks) {
					callbacks.onAuth({ url: "https://auth.example.com" });
					const code = await callbacks.onPrompt({ message: "code:" });
					return { refresh: "r-" + code, access: "a-" + code, expires: 9999999999999, extra_key: 42 };
				},
				async refreshToken(credentials) {
					return { refresh: credentials.refresh, access: credentials.access + "-fresh", expires: 9999999999999 };
				},
				getApiKey(credentials) { return credentials.access; }
			}
		});
	};`), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	extResult := extensions.LoadExtensions([]string{extPath}, "/proj", nil)
	if extResult.JSRuntime == nil {
		t.Fatal("no JSRuntime from LoadExtensions")
	}
	jrt := extResult.JSRuntime.(*extensions.JSRuntime)
	t.Cleanup(func() { jrt.Close() })
	if len(extResult.Runtime.PendingProviderRegistrations) != 1 {
		t.Fatalf("pending registrations = %d, want 1", len(extResult.Runtime.PendingProviderRegistrations))
	}

	// 2. Session + registry + runner with the pending registration; the fake
	// loader carries the real extension result (extensionJSRuntime resolves
	// through it).
	registry := NewModelRegistry(NewAuthStorage(filepath.Join(dir, "auth.json")), filepath.Join(dir, "models.json"))
	authStorage := NewAuthStorage(filepath.Join(dir, "auth2.json"))
	registry.authStorage = authStorage
	agent := sdk.NewAgent(sdk.AgentOptions{})
	s := &AgentSession{Agent: agent, modelRegistry: registry, resourceLoader: &stubResourceLoader{ext: extResult}}
	rt := extensions.CreateExtensionRuntime()
	rt.PendingProviderRegistrations = extResult.Runtime.PendingProviderRegistrations
	runner := extensions.NewExtensionRunner(nil, rt, "/proj", nil, registry)
	s.extensionRunner = runner
	s.bindExtensionCore(runner)

	// 3. The adapter is in the oauth registry (previously the delete-trap).
	p, ok := oauth.GetOAuthProvider("test-oauth")
	if !ok {
		t.Fatal("test-oauth missing from the oauth registry after flush — the RegisterOAuthProvider(id) delete-trap is back")
	}
	if p.UsesCallbackServer() != true {
		t.Error("UsesCallbackServer() = false, want true (bridged through the adapter)")
	}
	if p.Name() != "Test OAuth" {
		t.Errorf("Name() = %q, want Test OAuth", p.Name())
	}

	// 4. Login through the dialog-shaped callbacks: OnAuth observes the JS
	// onAuth, OnPrompt answers immediately, credentials land in auth.json.
	var authInfo oauth.OAuthAuthInfo
	err := authStorage.Login(context.Background(), "test-oauth", oauth.OAuthLoginCallbacks{
		OnAuth: func(info oauth.OAuthAuthInfo) { authInfo = info },
		OnPrompt: func(prompt oauth.OAuthPrompt) (string, error) {
			return "secret", nil
		},
		OnManualCodeInput: func() (string, error) {
			return "", fmt.Errorf("unexpected manual-code input")
		},
	})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if authInfo.URL != "https://auth.example.com" {
		t.Errorf("OnAuth url = %q, want https://auth.example.com", authInfo.URL)
	}
	cred := authStorage.Get("test-oauth")
	if cred == nil || !cred.IsOAuth() {
		t.Fatalf("stored credential = %+v, want an oauth credential", cred)
	}
	if cred.Refresh != "r-secret" || cred.Access != "a-secret" {
		t.Errorf("stored creds = %q/%q, want r-secret/a-secret (the JS onPrompt answer flowed through)", cred.Refresh, cred.Access)
	}
	if cred.Extra["extra_key"] != float64(42) {
		t.Errorf("Extra[extra_key] = %v, want 42", cred.Extra["extra_key"])
	}

	// 5. GetApiKey drives the JS getApiKey (sync fireJSON under j.mu).
	key, err := authStorage.GetApiKey(context.Background(), "test-oauth", nil)
	if err != nil || key != "a-secret" {
		t.Errorf("GetApiKey = %q, %v — want a-secret (the JS getApiKey delegate)", key, err)
	}

	// 6. Expire the stored token → the refresh path drives the JS
	// refreshToken and persists the refreshed credentials.
	authStorage.Set("test-oauth", AuthCredential{
		Type: "oauth", Refresh: cred.Refresh, Access: cred.Access,
		Expires: time.Now().Add(-time.Hour).UnixMilli(), Extra: cred.Extra,
	})
	key, err = authStorage.GetApiKey(context.Background(), "test-oauth", nil)
	if err != nil || key != "a-secret-fresh" {
		t.Errorf("GetApiKey after expiry = %q, %v — want a-secret-fresh (the JS refreshToken delegate)", key, err)
	}
	if refreshed := authStorage.Get("test-oauth"); refreshed == nil || refreshed.Access != "a-secret-fresh" {
		t.Errorf("persisted refreshed creds = %+v, want access a-secret-fresh", refreshed)
	}
}

// A builtin id's oauth registration survives a bridged flush targeting a
// DIFFERENT provider (no cross-contamination), and the adapter overwrites a
// builtin entry TS-faithfully when a bridged config targets the builtin id.
func TestBridgedOAuthAdapterRegistrySemantics(t *testing.T) {
	dir := t.TempDir()
	registry := NewModelRegistry(NewAuthStorage(filepath.Join(dir, "auth.json")), filepath.Join(dir, "models.json"))
	agent := sdk.NewAgent(sdk.AgentOptions{})
	s := &AgentSession{Agent: agent, modelRegistry: registry}
	s.bindExtensionCore(extensions.NewExtensionRunner(nil, extensions.CreateExtensionRuntime(), "/proj", nil, registry))

	before, ok := oauth.GetOAuthProvider("anthropic")
	if !ok {
		t.Fatal("anthropic builtin missing")
	}
	// A bridged config targeting the builtin id overwrites the entry (TS:
	// registerOAuthProvider sets unconditionally).
	registry.RegisterProvider("anthropic", &ProviderConfigInput{
		OAuth: &OAuthProviderConfig{Name: "Custom Anthropic", UsesCallbackServer: false,
			GetApiKey: func(creds oauth.OAuthCredentials) string { return creds.Access }},
	})
	after, ok := oauth.GetOAuthProvider("anthropic")
	if !ok {
		t.Fatal("anthropic entry deleted")
	}
	if after == before {
		t.Error("bridged config did not overwrite the builtin entry (TS registers unconditionally)")
	}
	if after.Name() != "Custom Anthropic" {
		t.Errorf("Name() = %q, want Custom Anthropic", after.Name())
	}
	// Reset restores the builtin (Refresh → ResetOAuthProviders semantics).
	oauth.ResetOAuthProviders()
	restored, ok := oauth.GetOAuthProvider("anthropic")
	if !ok || restored == after {
		t.Error("ResetOAuthProviders did not restore the builtin anthropic provider")
	}
}
