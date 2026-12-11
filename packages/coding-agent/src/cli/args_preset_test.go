package cli

import "testing"

func TestParseArgsPreset(t *testing.T) {
	if got := ParseArgs([]string{"--preset", "bare", "hello"}); got.Preset != "bare" || len(got.Messages) != 1 {
		t.Errorf("--preset bare → Preset=%q Messages=%v", got.Preset, got.Messages)
	}
	if got := ParseArgs([]string{"hello"}); got.Preset != "" {
		t.Errorf("no flag → Preset=%q, want empty", got.Preset)
	}
}
