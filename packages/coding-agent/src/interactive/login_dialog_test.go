package interactive

// login_dialog_test.go verifies the dialog's content builders + the input flow
// (typing → submit delivers to promptCh; escape cancels) WITHOUT a real
// AuthStorage.Login flow (engine=nil; cancelFn stubbed). The full OAuth device
// flow is exercised end-to-end only with a configured provider on a real
// terminal. Same package → we can set promptActive/cancelFn directly.

import (
	"context"
	"strings"
	"testing"

	"ycode/packages/coding-agent/src/core/tui/theme"
	llm "ycode/packages/llm/src"
	"ycode/packages/llm/src/utils/oauth"
)

// oauthDialogStub is a minimal OAuthProviderInterface double for the dialog
// pins (the registry read must see bridged-style providers).
type oauthDialogStub struct {
	id, name           string
	usesCallbackServer bool
}

func (s *oauthDialogStub) ID() string   { return s.id }
func (s *oauthDialogStub) Name() string { return s.name }
func (s *oauthDialogStub) Login(ctx context.Context, callbacks oauth.OAuthLoginCallbacks) (oauth.OAuthCredentials, error) {
	return oauth.OAuthCredentials{}, nil
}
func (s *oauthDialogStub) RefreshTokens(ctx context.Context, credentials oauth.OAuthCredentials) (oauth.OAuthCredentials, error) {
	return credentials, nil
}
func (s *oauthDialogStub) GetApiKey(credentials oauth.OAuthCredentials) string {
	return credentials.Access
}
func (s *oauthDialogStub) UsesCallbackServer() bool { return s.usesCallbackServer }
func (s *oauthDialogStub) ModifyModels(models []llm.Model[llm.Api], credentials oauth.OAuthCredentials) []llm.Model[llm.Api] {
	return models
}

var _ oauth.OAuthProviderInterface = (*oauthDialogStub)(nil)

// F3: the dialog consumes UsesCallbackServer from the oauth registry — the
// first Go consumer of the flag (TS interactive-mode.ts:4685). A bridged
// provider registered with usesCallbackServer: true arms the paste input on
// onAuth; one without (device-flow shape) does not.
func TestLoginProviderUsesCallbackServer(t *testing.T) {
	ensureTheme()
	installAppKeybindings()
	th := theme.GetTheme()

	withStub := &oauthDialogStub{id: "dlg-cb", name: "With Callback", usesCallbackServer: true}
	withoutStub := &oauthDialogStub{id: "dlg-nocb", name: "Without Callback", usesCallbackServer: false}
	oauth.RegisterOAuthProviderObject(withStub)
	oauth.RegisterOAuthProviderObject(withoutStub)
	t.Cleanup(oauth.ResetOAuthProviders)

	if !loginProviderUsesCallbackServer("dlg-cb") {
		t.Error("dlg-cb: UsesCallbackServer not read as true (the flag must reach the dialog)")
	}
	if loginProviderUsesCallbackServer("dlg-nocb") {
		t.Error("dlg-nocb: UsesCallbackServer read as true")
	}
	if loginProviderUsesCallbackServer("dlg-unknown") {
		t.Error("unknown id: read as true (TS `?? false`)")
	}

	// The paste prompt arms on onAuth for the callback-server provider (the
	// dialog object is engine-nil-safe here: only the show* builders run).
	d := NewLoginDialog(nil, "dlg-cb", "With Callback", th, func(bool, string) {})
	d.cancelFn = func() {}
	if d.promptActive {
		t.Error("promptActive set before any flow event")
	}
	d.showAuth("https://example/auth", "")
	// Simulate the Start wiring's OnAuth branch for the flag:
	if loginProviderUsesCallbackServer(d.provider) {
		d.showPrompt("Paste redirect URL below, or complete login in browser:", "")
		d.promptActive = true
	}
	if !d.promptActive {
		t.Error("paste input not armed for a callback-server provider")
	}
	joined := strings.Join(d.Render(80), "\n")
	if !strings.Contains(joined, "Paste redirect URL below") {
		t.Error("paste prompt missing from render")
	}

	// Device-flow shape: no paste arm.
	if loginProviderUsesCallbackServer("dlg-nocb") {
		t.Error("device-flow provider must not arm the paste input")
	}
}

func TestLoginDialogShowAndPrompt(t *testing.T) {
	ensureTheme()
	installAppKeybindings()
	th := theme.GetTheme()

	d := NewLoginDialog(nil, "test-provider", "TestProvider", th, func(bool, string) {})
	d.cancelFn = func() {} // stub: avoid nil-panic if escape fires before Start

	// Render: borders + title + initial waiting state.
	joined := strings.Join(d.Render(80), "\n")
	if !strings.Contains(joined, "Login to TestProvider") {
		t.Error("title missing from render")
	}
	if !strings.Contains(joined, "Starting login...") {
		t.Error("initial waiting message missing")
	}

	// showAuth adds the OSC8-hyperlinked URL + click hint.
	d.showAuth("https://example/auth", "Open this URL")
	joined = strings.Join(d.Render(80), "\n")
	if !strings.Contains(joined, "https://example/auth") {
		t.Error("auth URL missing after showAuth")
	}
	if !strings.Contains(joined, "Ctrl+click to open") {
		t.Error("click hint missing")
	}

	// Prompt flow: showPrompt lays out the input; typing + submit delivers the
	// value to promptCh (what the blocking OnPrompt waits on).
	d.showPrompt("Enter code:", "123456")
	d.promptActive = true
	d.HandleInput("a")
	d.HandleInput("b")
	d.HandleInput("c")
	d.HandleInput("\r") // submit (enter/CR)
	select {
	case v := <-d.promptCh:
		if v != "abc" {
			t.Errorf("prompt input = %q, want abc", v)
		}
	default:
		t.Error("submit did not deliver input to promptCh")
	}

	// Escape cancels (fires cancelFn).
	cancelled := false
	d.cancelFn = func() { cancelled = true }
	d.HandleInput("\x1b") // escape
	if !cancelled {
		t.Error("escape did not fire cancel")
	}
}
