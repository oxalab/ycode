package interactive

// terminal_settings_test.go covers applyTerminalSettings: terminal.clearOnShrink
// from settings.json reaches the engine (TS interactive-mode.ts:364).

import (
	"os"
	"path/filepath"
	"testing"

	core "ycode/packages/coding-agent/src/core"
)

func TestApplyTerminalSettingsClearOnShrink(t *testing.T) {
	t.Setenv("PI_CLEAR_ON_SHRINK", "")
	agentDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(agentDir, "settings.json"),
		[]byte(`{"terminal": {"clearOnShrink": true}}`), 0644); err != nil {
		t.Fatal(err)
	}
	o := newTestOrchestratorEngine(t)
	o.settings = core.NewSettingsManager(core.NewFileSettingsStorage(t.TempDir(), agentDir))
	if o.engine.ClearOnShrink() {
		t.Fatal("precondition: engine clearOnShrink already true")
	}
	o.applyTerminalSettings()
	if !o.engine.ClearOnShrink() {
		t.Fatal("applyTerminalSettings did not push terminal.clearOnShrink=true to the engine")
	}
}

func TestApplyTerminalSettingsNilSettings(t *testing.T) {
	o := newTestOrchestratorEngine(t)
	o.applyTerminalSettings() // must not panic
}
