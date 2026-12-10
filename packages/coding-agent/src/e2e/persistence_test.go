package e2e

// Roadmap E2 session persistence: a real session file written under the
// sandbox session dir, resumed by a second process via --session <path>,
// then manipulated live over RPC (new_session / switch_session) with the
// extension's session_start notify pinning each replacement reason.

import (
	"strings"
	"testing"
	"time"
)

func TestRPCSessionPersistResume(t *testing.T) {
	sb := newSandbox(t)
	srv1 := newLLMServer(t, func(body map[string]any) []string {
		return textChunks("ONE")
	})
	writeModelsConfig(t, sb, srv1.url())
	extPath := writeExtension(t, sb.projectDir+"/sentinel.txt")

	// --- Process 1: fresh persisted session, one turn ---
	p1 := startRPCSession(t, sb, extPath)
	if m := p1.waitNotify("e2e-loaded:startup", rpcWait); m == nil {
		t.Fatalf("process 1 missing session_start(startup) notify; stderr:\n%s", p1.stderr.String())
	}

	resp := p1.request(t, "prompt", map[string]any{"message": "persist-me"}, rpcWait)
	mustSuccess(t, resp, "prompt persist")
	if p1.pumpUntil(func(m map[string]any) bool {
		return m["EventType"] == "agent_end"
	}, 60*time.Second) == nil {
		t.Fatalf("no agent_end in process 1; stderr:\n%s", p1.stderr.String())
	}

	st := p1.request(t, "get_state", nil, rpcWait)
	sd, _ := st["data"].(map[string]any)
	if sd == nil {
		t.Fatalf("get_state data missing: %v", st)
	}
	sessionFile, _ := sd["sessionFile"].(string)
	sessionID, _ := sd["sessionId"].(string)
	if sessionFile == "" || sessionID == "" {
		t.Fatalf("sessionFile/sessionId empty in persisted mode: %v", sd)
	}
	if model, _ := sd["model"].(map[string]any); model == nil || model["id"] != "e2e-model" {
		t.Fatalf("model not reported: %v", sd["model"])
	}

	// The file exists (lazy flush happened at the assistant message) with the
	// full fresh-session entry set.
	entries := readSessionFile(t, sessionFile)
	if id, _ := entries[0]["id"].(string); id != sessionID {
		t.Fatalf("header id %q != state sessionId %q", id, sessionID)
	}
	types := entryTypes(entries)
	for _, want := range []string{"model_change", "thinking_level_change", "message"} {
		if !contains(types, want) {
			t.Fatalf("session file missing %s entry; types=%v", want, types)
		}
	}

	p1.closeStdin()
	if err := p1.waitExit(15 * time.Second); err != nil {
		t.Fatalf("process 1 exit: %v; stderr:\n%s", err, p1.stderr.String())
	}

	// --- Process 2: resume the file via --session ---
	srv2 := newLLMServer(t, func(body map[string]any) []string {
		// The rebuilt transcript must already carry process 1's turn.
		if !containsText(userTexts(body), "persist-me") {
			t.Errorf("resumed request missing prior user turn; %s", messageDump(body))
		}
		hasAssistant := false
		msgs, _ := body["messages"].([]any)
		for _, m := range msgs {
			if mm, ok := m.(map[string]any); ok && mm["role"] == "assistant" &&
				strings.Contains(flatText(mm), "ONE") {
				hasAssistant = true
			}
		}
		if !hasAssistant {
			t.Errorf("resumed request missing prior assistant text ONE; %s", messageDump(body))
		}
		return textChunks("TWO")
	})
	writeModelsConfig(t, sb, srv2.url())

	p2 := startRPCSession(t, sb, extPath, "--session", sessionFile)
	if m := p2.waitNotify("e2e-loaded:", rpcWait); m == nil {
		t.Fatalf("process 2 missing session_start notify; stderr:\n%s", p2.stderr.String())
	}

	resp = p2.request(t, "prompt", map[string]any{"message": "resume-turn"}, rpcWait)
	mustSuccess(t, resp, "prompt resume")
	if p2.pumpUntil(func(m map[string]any) bool {
		return m["EventType"] == "agent_end"
	}, 60*time.Second) == nil {
		t.Fatalf("no agent_end in process 2; stderr:\n%s", p2.stderr.String())
	}

	last := p2.request(t, "get_last_assistant_text", nil, rpcWait)
	if text, _ := last["data"].(map[string]any)["text"].(string); text != "TWO" {
		t.Fatalf("resumed final text = %q, want TWO", text)
	}
	msgs := p2.request(t, "get_messages", nil, rpcWait)
	mb := dataJSON(t, msgs)
	for _, want := range []string{"persist-me", "ONE", "TWO"} {
		if !strings.Contains(mb, want) {
			t.Fatalf("resumed transcript missing %q", want)
		}
	}
	st = p2.request(t, "get_state", nil, rpcWait)
	if sd2, _ := st["data"].(map[string]any); sd2 != nil {
		if f, _ := sd2["sessionFile"].(string); f != sessionFile {
			t.Fatalf("resumed sessionFile = %q, want %q", f, sessionFile)
		}
	}

	// --- Live replacement over RPC: new_session, then switch back ---
	nresp := p2.request(t, "new_session", nil, rpcWait)
	mustSuccess(t, nresp, "new_session")
	if m := p2.waitNotify("e2e-loaded:new", rpcWait); m == nil {
		t.Fatalf("new_session did not re-fire session_start(reason new); stderr:\n%s", p2.stderr.String())
	}
	st = p2.request(t, "get_state", nil, rpcWait)
	if sd3, _ := st["data"].(map[string]any); sd3 != nil {
		if mc, _ := sd3["messageCount"].(float64); mc != 0 {
			t.Fatalf("messageCount after new_session = %v, want 0", sd3["messageCount"])
		}
		if f, _ := sd3["sessionFile"].(string); f == sessionFile {
			t.Fatalf("new_session reused the old file: %q", f)
		}
	}

	sresp := p2.request(t, "switch_session", map[string]any{"sessionPath": sessionFile}, rpcWait)
	mustSuccess(t, sresp, "switch_session")
	if m := p2.waitNotify("e2e-loaded:resume", rpcWait); m == nil {
		t.Fatalf("switch_session did not re-fire session_start(reason resume); stderr:\n%s", p2.stderr.String())
	}
	msgs = p2.request(t, "get_messages", nil, rpcWait)
	mb = dataJSON(t, msgs)
	if !strings.Contains(mb, "persist-me") || !strings.Contains(mb, "TWO") {
		t.Fatalf("switched-back transcript lost history")
	}

	if errs := p2.extensionErrors(); len(errs) > 0 {
		t.Fatalf("extension_error lines: %v", errs)
	}
	p2.closeStdin()
	if err := p2.waitExit(15 * time.Second); err != nil {
		t.Fatalf("process 2 exit: %v; stderr:\n%s", err, p2.stderr.String())
	}
}

// entryTypes collects the "type" of every session entry.
func entryTypes(entries []map[string]any) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		t, _ := e["type"].(string)
		out = append(out, t)
	}
	return out
}
