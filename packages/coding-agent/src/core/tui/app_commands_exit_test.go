package tui

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// The legacy Bubble-Tea TUI autocompletes from BuiltinSlashCommands, so every
// quit alias listed there must actually quit here too.
func TestHandleSlashCommandExitQuits(t *testing.T) {
	for _, in := range []string{"/quit", "/exit"} {
		_, cmd, handled := App{}.handleSlashCommand(in)
		if !handled || cmd == nil {
			t.Fatalf("%s: handled=%v cmd=%v, want handled quit", in, handled, cmd != nil)
		}
		if _, ok := cmd().(tea.QuitMsg); !ok {
			t.Fatalf("%s: cmd() is not tea.QuitMsg", in)
		}
	}
}
