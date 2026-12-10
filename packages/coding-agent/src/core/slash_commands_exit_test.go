package ycode

import "testing"

// /exit is a Go-side alias of /quit (both TUIs handle it); it must be listed so
// autocomplete and /help surface it.
func TestBuiltinSlashCommandsListExit(t *testing.T) {
	for _, c := range BuiltinSlashCommands {
		if c.Name == "exit" {
			return
		}
	}
	t.Fatal(`BuiltinSlashCommands has no "exit" entry`)
}
