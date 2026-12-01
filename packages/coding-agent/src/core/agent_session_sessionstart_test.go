package ycode

import (
	"os"
	"path/filepath"
	"testing"

	sdk "ycode/packages/agent-sdk/src"
	"ycode/packages/coding-agent/src/core/extensions"
)

// TestSessionStartDeliveredThroughBindExtensions pins the E1 live-binary
// finding at unit tier: the bind-time session_start emission must actually
// reach pi.on("session_start") handlers with a working ctx.ui. Two stacked
// defects hid this for the whole life of the binary (in-process tests
// hand-built ctx maps and never drove the real path):
//   - the typed SessionStartEvent struct can't cross Runner.Emit's
//     map[string]any assertion (now sessionStartEventMap), and the
//     fresh-session default even lacked Type;
//   - CreateContext stored ctx["ui"] as a struct VALUE while BuildJSContext
//     asserts *ExtensionUIContext — ctx.ui was undefined for every real
//     session handler.
func TestSessionStartDeliveredThroughBindExtensions(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "probe.ts")
	if err := os.WriteFile(p, []byte(`export default function (pi) {
  pi.on("session_start", function (event, ctx) {
    ctx.ui.notify("PROBE_NOTIFY");
  });
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	result := extensions.LoadExtensions([]string{p}, dir, nil)
	if result.JSRuntime == nil {
		t.Fatal("no JSRuntime")
	}
	jrt := result.JSRuntime.(*extensions.JSRuntime)
	defer jrt.Close()
	if len(result.Errors) > 0 {
		t.Fatalf("load errors: %v", result.Errors)
	}
	if len(result.Extensions) != 1 || len(result.Extensions[0].Handlers["session_start"]) != 1 {
		t.Fatalf("handler not registered: %+v", result.Extensions)
	}

	s := &AgentSession{
		Agent:          sdk.NewAgent(sdk.AgentOptions{}),
		SessionManager: NewSessionManager(dir, filepath.Join(t.TempDir(), "sessions")),
	}
	runner := extensions.NewExtensionRunner(result.Extensions, result.Runtime, dir, nil, nil)
	s.extensionRunner = runner
	// Production sets the event via the NewAgentSession default or the
	// resume/fork/new constructors; the bare struct mirrors that with the
	// same Type/Reason the fresh-session default carries.
	s.sessionStartEvent = extensions.SessionStartEvent{Type: "session_start", Reason: "startup"}
	s.bindExtensionCore(runner)

	var notified []string
	if err := s.BindExtensions(ExtensionBindings{
		UIContext: extensions.ExtensionUIContext{
			Notify: func(message, level string) {
				notified = append(notified, message)
			},
		},
	}); err != nil {
		t.Fatalf("BindExtensions: %v", err)
	}
	if len(notified) == 0 {
		t.Fatalf("session_start handler never fired (no notify)")
	}
	if notified[0] != "PROBE_NOTIFY" {
		t.Fatalf("notify = %q", notified[0])
	}
}
