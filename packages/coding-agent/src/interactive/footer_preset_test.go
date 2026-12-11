package interactive

import (
	"strings"
	"testing"

	core "ycode/packages/coding-agent/src/core"
	"ycode/packages/coding-agent/src/core/tui/theme"
	sdk "ycode/packages/agent-sdk/src"
	llm "ycode/packages/llm/src"
)

// TestFooterShowsPinnedPreset: line 1 carries the session's pinned preset.
func TestFooterShowsPinnedPreset(t *testing.T) {
	ensureTheme()
	dir := t.TempDir()
	sm := core.NewSessionManager(dir, dir)
	s := &core.AgentSession{SessionManager: sm, Agent: sdk.NewAgent(sdk.AgentOptions{
		// No model ID → Render skips the registry/OAuth lookup.
		InititalState: &sdk.PartialAgentState{Model: &llm.Model[llm.Api]{}},
	})}
	f := NewFooter(s, nil, theme.GetTheme(), false)

	if got := strings.Join(f.Render(200), "\n"); strings.Contains(got, "preset:") {
		t.Errorf("no preset pinned, footer should not show one:\n%s", got)
	}
	bare := core.BuiltinPresets()[core.PresetBare]
	sm.SetPreset(&bare)
	if got := strings.Join(f.Render(200), "\n"); !strings.Contains(got, "preset: bare") {
		t.Errorf("footer missing preset badge:\n%s", got)
	}
}
