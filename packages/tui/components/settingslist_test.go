package components

import (
	"strings"
	"testing"

	"ycode/packages/tui"
)

func plainSettingsTheme() SettingsListTheme {
	id := func(s string) string { return s }
	return SettingsListTheme{
		Label:       func(s string, _ bool) string { return s },
		Value:       func(s string, _ bool) string { return s },
		Description: id, Cursor: "> ", Hint: id,
	}
}

// Cycling a value and picking one from a submenu must update the displayed
// value (activateItem works on a copy; the fix writes back via UpdateValue).
func TestSettingsListValueWriteBack(t *testing.T) {
	var changes []string
	items := []SettingItem{
		{ID: "mode", Label: "Mode", CurrentValue: "one", Values: []string{"one", "two"}},
		{ID: "pick", Label: "Pick", CurrentValue: "x", Submenu: func(cur string, done func(string)) tui.Component {
			done("y")
			return nil
		}},
	}
	for _, search := range []bool{false, true} {
		l := NewSettingsList(append([]SettingItem{}, items...), 10, plainSettingsTheme(),
			func(id, v string) { changes = append(changes, id+"="+v) }, nil, SettingsListOptions{EnableSearch: search})
		l.HandleInput("\r")
		l.HandleInput("\r") // two → one → two would hide a missing write-back; one→two→one must show "one" again
		l.HandleInput("\r")
		out := strings.Join(l.Render(80), "\n")
		if !strings.Contains(out, "two") {
			t.Errorf("search=%v: cycled value not shown:\n%s", search, out)
		}
		l.HandleInput("\x1b[B")
		l.HandleInput("\r")
		out = strings.Join(l.Render(80), "\n")
		if !strings.Contains(out, "y") || strings.Contains(out, " x") {
			t.Errorf("search=%v: submenu value not shown:\n%s", search, out)
		}
	}
	if len(changes) != 8 || changes[0] != "mode=two" || changes[1] != "mode=one" || changes[2] != "mode=two" {
		t.Errorf("changes = %v", changes)
	}
}
