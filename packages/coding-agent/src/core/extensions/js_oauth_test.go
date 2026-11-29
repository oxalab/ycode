package extensions

// js_oauth_test.go — F3 pins for the bridged-oauth reverse-invocation
// contract: a JS extension's provider `oauth` object crosses the bridge as
// pinned function handles, and Go can drive login(callbacks) /
// refreshToken(credentials) / getApiKey(credentials) through the runtime
// without parking the JS thread (begin eval → notifies → settles → done).

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// oauthFixtureJS is the documented extension oauth shape (extensions.md
// corporate-ai example): login reports onAuth, awaits onPrompt, reports
// progress, returns credentials with an extra key; refreshToken appends
// "-fresh" to the access token; getApiKey returns credentials.access.
const oauthFixtureJS = `module.exports = function (pi) {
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
				callbacks.onProgress("got " + code);
				return { refresh: "r-" + code, access: "a-" + code, expires: 9999999999999, extra_key: 42 };
			},
			async refreshToken(credentials) {
				return { refresh: credentials.refresh, access: credentials.access + "-fresh", expires: 9999999999999 };
			},
			getApiKey(credentials) {
				return credentials.access;
			}
		}
	});
};`

// newOAuthFixture loads an extension registering test-oauth and returns the
// runtime plus the pinned handles from the pending-provider registration.
func newOAuthFixture(t *testing.T) (*JSRuntime, *JSOAuthHandles) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "oauth-ext.ts")
	if err := os.WriteFile(p, []byte(oauthFixtureJS), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	result := LoadExtensions([]string{p}, "/test/cwd", nil)
	if result.JSRuntime == nil {
		t.Fatal("LoadExtensions produced no JSRuntime")
	}
	jrt := result.JSRuntime.(*JSRuntime)
	t.Cleanup(func() { jrt.Close() })
	if len(result.Runtime.PendingProviderRegistrations) != 1 {
		t.Fatalf("pending registrations = %d, want 1", len(result.Runtime.PendingProviderRegistrations))
	}
	h, ok := result.Runtime.PendingProviderRegistrations[0].Config.OAuth.(*JSOAuthHandles)
	if !ok {
		t.Fatalf("OAuth = %T, want *JSOAuthHandles (functions must survive the bridge as handles)", result.Runtime.PendingProviderRegistrations[0].Config.OAuth)
	}
	return jrt, h
}

func TestBridgedOAuthHandlesPinned(t *testing.T) {
	_, h := newOAuthFixture(t)
	if h.ProviderID != "test-oauth" {
		t.Errorf("ProviderID = %q, want test-oauth", h.ProviderID)
	}
	if h.Name != "Test OAuth" {
		t.Errorf("Name = %q, want Test OAuth", h.Name)
	}
	if !h.UsesCallbackServer {
		t.Error("UsesCallbackServer = false, want true")
	}
	if h.LoginHandle == 0 || h.RefreshHandle == 0 || h.GetApiKeyHandle == 0 {
		t.Errorf("handles = login %d refresh %d getApiKey %d — all must be pinned", h.LoginHandle, h.RefreshHandle, h.GetApiKeyHandle)
	}
	if h.ModifyModelsHandle != 0 {
		t.Errorf("ModifyModelsHandle = %d, want 0 (optional hook absent)", h.ModifyModelsHandle)
	}
}

// A config whose oauth object lacks a login fn is not a usable oauth
// provider — the bridge must leave OAuth nil (not a half-formed handle set).
func TestBridgedOAuthHandlesRequireLoginFn(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "no-login.ts")
	if err := os.WriteFile(p, []byte(`module.exports = function (pi) {
		pi.registerProvider("bad-oauth", {
			baseUrl: "https://x", api: "openai-completions",
			oauth: { name: "No Login" }
		});
	};`), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	result := LoadExtensions([]string{p}, "/test/cwd", nil)
	if result.JSRuntime == nil {
		t.Fatal("no JSRuntime")
	}
	t.Cleanup(func() { result.JSRuntime.(*JSRuntime).Close() })
	cfg := result.Runtime.PendingProviderRegistrations[0].Config
	if cfg.OAuth != nil {
		t.Errorf("OAuth = %T, want nil (no login fn → not a usable oauth provider)", cfg.OAuth)
	}
}

// The full login choreography: begin → auth notify → prompt notify → settle
// with the user's answer → progress notify (the continuation ran) → done
// with credentials (extra keys survive).
func TestBridgedOAuthLoginFlow(t *testing.T) {
	jrt, h := newOAuthFixture(t)
	call := jrt.BeginOAuthLogin(h.LoginHandle, nil)

	readNotify := func() OAuthCallNotify {
		select {
		case n := <-call.NotifyCh:
			return n
		case <-time.After(2 * time.Second):
			t.Fatal("no notify within 2s")
			return OAuthCallNotify{}
		}
	}

	if n := readNotify(); n.Kind != "auth" {
		t.Fatalf("first notify kind = %q, want auth", n.Kind)
	} else if n.Payload == "" || !containsJSONString(n.Payload, "https://auth.example.com") {
		t.Errorf("auth payload = %q, want the onAuth url", n.Payload)
	}
	if n := readNotify(); n.Kind != "prompt" {
		t.Fatalf("second notify kind = %q, want prompt", n.Kind)
	} else if n.Payload == "" || !containsJSONString(n.Payload, "code:") {
		t.Errorf("prompt payload = %q, want the onPrompt message", n.Payload)
	}

	// The user answers; the settle's fresh eval runs the continuation.
	if err := jrt.SettleOAuthWait(call.CallID, true, "secret"); err != nil {
		t.Fatalf("SettleOAuthWait: %v", err)
	}
	if n := readNotify(); n.Kind != "progress" || !containsJSONString(n.Payload, "got secret") {
		t.Errorf("progress notify = %+v, want the post-await continuation", n)
	}

	select {
	case res := <-call.DoneCh:
		if !res.OK {
			t.Fatalf("done payload = %q, want a settlement", res.Payload)
		}
		creds, err := ParseOAuthCredentialsJSON(res.Payload)
		if err != nil {
			t.Fatalf("parse creds: %v", err)
		}
		if creds.Refresh != "r-secret" || creds.Access != "a-secret" {
			t.Errorf("creds = %+v, want refresh r-secret / access a-secret", creds)
		}
		if v, ok := creds.Extra["extra_key"].(float64); !ok || v != 42 {
			t.Errorf("Extra[extra_key] = %v (%T), want 42 (extra keys persist like TS's spread)", creds.Extra["extra_key"], creds.Extra["extra_key"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("login did not settle within 2s")
	}
}

// Escape: CancelOAuthWait rejects the pending wait; the login fn's await
// throws; the promise rejects and DoneCh carries the TS-identical message.
func TestBridgedOAuthLoginCancel(t *testing.T) {
	jrt, h := newOAuthFixture(t)
	call := jrt.BeginOAuthLogin(h.LoginHandle, nil)
	<-call.NotifyCh // auth
	<-call.NotifyCh // prompt (pending)
	if err := jrt.CancelOAuthWait(call.CallID); err != nil {
		t.Fatalf("CancelOAuthWait: %v", err)
	}
	select {
	case res := <-call.DoneCh:
		if res.OK {
			t.Errorf("done OK = true, want false (the wait rejection must reach the fn)")
		}
		if res.Payload != "Login cancelled" {
			t.Errorf("done payload = %q, want 'Login cancelled'", res.Payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancel did not settle within 2s")
	}
}

// onSelect has no Go/dialog consumer — the wait settles as a rejection (the
// TS cancel observable), which the fn sees and the call ends with that
// message.
func TestBridgedOAuthSelectUnsupported(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "select-ext.ts")
	if err := os.WriteFile(p, []byte(`module.exports = function (pi) {
		pi.registerProvider("select-oauth", {
			baseUrl: "https://x", api: "openai-completions",
			oauth: {
				name: "Select OAuth",
				async login(callbacks) {
					await callbacks.onSelect({ message: "pick", options: [{ id: "a", label: "A" }] });
					return { refresh: "r", access: "a", expires: 1 };
				},
				async refreshToken(c) { return c; },
				getApiKey(c) { return c.access; }
			}
		});
	};`), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	result := LoadExtensions([]string{p}, "/test/cwd", nil)
	jrt := result.JSRuntime.(*JSRuntime)
	t.Cleanup(func() { jrt.Close() })
	h := result.Runtime.PendingProviderRegistrations[0].Config.OAuth.(*JSOAuthHandles)

	call := jrt.BeginOAuthLogin(h.LoginHandle, nil)
	<-call.NotifyCh // select notify
	// The core pump (bridgedOAuthHandleNotify) settles "select" as a
	// rejection — drive the same settle here to pin the mechanism.
	if err := jrt.SettleOAuthWait(call.CallID, false, "onSelect is not supported in this build"); err != nil {
		t.Fatalf("SettleOAuthWait: %v", err)
	}
	select {
	case res := <-call.DoneCh:
		if res.OK {
			t.Error("done OK = true, want false (onSelect settles as a rejection)")
		}
		if res.Payload != "onSelect is not supported in this build" {
			t.Errorf("done payload = %q", res.Payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("select rejection did not settle within 2s")
	}
}

// The callbacks.signal facade is the caller's live F4 signal: a
// pre-cancelled ctx reads aborted=true inside the login fn.
func TestBridgedOAuthSignalFacadeLive(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "signal-ext.ts")
	if err := os.WriteFile(p, []byte(`module.exports = function (pi) {
		pi.registerProvider("signal-oauth", {
			baseUrl: "https://x", api: "openai-completions",
			oauth: {
				name: "Signal OAuth",
				async login(callbacks) {
					callbacks.onProgress("aborted=" + (callbacks.signal ? callbacks.signal.aborted : "no-signal"));
					return { refresh: "r", access: "a", expires: 1 };
				},
				async refreshToken(c) { return c; },
				getApiKey(c) { return c.access; }
			}
		});
	};`), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	result := LoadExtensions([]string{p}, "/test/cwd", nil)
	jrt := result.JSRuntime.(*JSRuntime)
	t.Cleanup(func() { jrt.Close() })
	h := result.Runtime.PendingProviderRegistrations[0].Config.OAuth.(*JSOAuthHandles)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	call := jrt.BeginOAuthLogin(h.LoginHandle, jrt.SignalFacade(ctx))
	select {
	case n := <-call.NotifyCh:
		if n.Kind != "progress" || !containsJSONString(n.Payload, "aborted=true") {
			t.Errorf("notify = %+v, want aborted=true (the live facade over the cancelled ctx)", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no notify within 2s")
	}
	<-call.DoneCh
}

// Refresh: no callbacks (TS contract), the credentials round-trip and the
// fn's rewrite lands.
func TestBridgedOAuthRefreshFlow(t *testing.T) {
	jrt, h := newOAuthFixture(t)
	credsJSON := `{"refresh":"r-1","access":"a-1","expires":123}`
	call := jrt.BeginOAuthRefresh(h.RefreshHandle, credsJSON)
	select {
	case res := <-call.DoneCh:
		if !res.OK {
			t.Fatalf("done payload = %q, want a settlement", res.Payload)
		}
		creds, err := ParseOAuthCredentialsJSON(res.Payload)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if creds.Access != "a-1-fresh" || creds.Refresh != "r-1" {
			t.Errorf("creds = %+v, want access a-1-fresh / refresh r-1", creds)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("refresh did not settle within 2s")
	}
}

// getApiKey is a synchronous string fn driven via fireJSON — no flow, no
// promises.
func TestBridgedOAuthGetApiKey(t *testing.T) {
	jrt, h := newOAuthFixture(t)
	if got := jrt.CallOAuthGetApiKey(h.GetApiKeyHandle, `{"refresh":"r","access":"the-key","expires":1}`); got != "the-key" {
		t.Errorf("getApiKey = %q, want the-key (credentials.access)", got)
	}
	if got := jrt.CallOAuthGetApiKey(0, `{}`); got != "" {
		t.Errorf("getApiKey(0) = %q, want empty (no handle)", got)
	}
}

// Close must deliver a failure to every pending call — no caller blocks
// forever on DoneCh after the runtime dies.
func TestBridgedOAuthCloseDeliversFailure(t *testing.T) {
	jrt, h := newOAuthFixture(t)
	call := jrt.BeginOAuthLogin(h.LoginHandle, nil)
	<-call.NotifyCh // auth (fn now awaits onPrompt — pending)
	jrt.Close()
	select {
	case res := <-call.DoneCh:
		if res.OK {
			t.Error("done OK = true after Close, want false")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not deliver to the pending call")
	}
}

// ParseOAuthCredentialsJSON pins the credentials shape: refresh/access/
// expires by key, everything else into Extra (TS spreads the whole object).
func TestParseOAuthCredentialsJSON(t *testing.T) {
	creds, err := ParseOAuthCredentialsJSON(`{"refresh":"r","access":"a","expires":123.0,"account_id":"x","nested":{"k":1}}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if creds.Refresh != "r" || creds.Access != "a" || creds.Expires != 123 {
		t.Errorf("creds = %+v", creds)
	}
	if creds.Extra["account_id"] != "x" || creds.Extra["nested"] == nil {
		t.Errorf("Extra = %v, want the non-credential keys", creds.Extra)
	}
	if _, err := ParseOAuthCredentialsJSON("not-json"); err == nil {
		t.Error("parse of garbage should fail")
	}
	// Round-trip: OAuthCredentialsJSON restores the JS object shape.
	j, err := OAuthCredentialsJSON(creds)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	again, err := ParseOAuthCredentialsJSON(j)
	if err != nil || again.Access != "a" || again.Extra["account_id"] != "x" {
		t.Errorf("round-trip = %+v (%q), want access + Extra preserved", again, j)
	}
}

// containsJSONString reports whether the JSON payload contains the given
// string value (a small helper avoiding full-shape pins for notify payloads).
func containsJSONString(payload, want string) bool {
	return strings.Contains(payload, want)
}
