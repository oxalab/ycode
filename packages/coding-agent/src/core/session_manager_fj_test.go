package ycode

// F-J regression: NewSessionManager with an explicit (non-default) session
// dir must CREATE the dir (TS session-manager.ts:685-689 constructor parity).
// The historical constructor skipped os.MkdirAll in the explicit-dir branch,
// and persistEntry's OpenFile(O_CREATE) then failed silently — nothing ever
// persisted for embedders passing a custom dir. The default-dir path was
// never affected (GetDefaultSessionDir MkdirAlls its own dir).

import (
	"os"
	"path/filepath"
	"testing"

	"ycode/packages/coding-agent/src/core/compaction"
	llm "ycode/packages/llm/src"
)

func TestNewSessionManagerCreatesExplicitDir(t *testing.T) {
	base := t.TempDir()
	// Deliberately nested + nonexistent: only a constructor MkdirAll can make
	// this path persistable.
	dir := filepath.Join(base, "nested", "custom-sessions")

	sm := NewSessionManager(base, dir)
	if sm.GetSessionDir() != dir {
		t.Fatalf("session dir = %q, want the explicit %q", sm.GetSessionDir(), dir)
	}

	// persistEntry gates on an assistant message, then OpenFile(O_CREATE)s the
	// file — under the mutant the open fails and the file never appears.
	sm.appendEntry(&compaction.SessionEntry{
		Type:      compaction.EntryTypeMessage,
		ID:        "fj-entry-1",
		Timestamp: currentTimeMillis(),
		Message: llm.AssistantMessage{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.TextContent{Type: "text", Text: "FJ"}},
		},
	})

	if _, err := os.Stat(sm.GetSessionFile()); err != nil {
		t.Fatalf("session file not persisted under the explicit dir (F-J): %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("explicit session dir not created by the constructor (F-J): %v", err)
	}
}
