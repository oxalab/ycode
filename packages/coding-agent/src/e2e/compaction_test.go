package e2e

// Roadmap E2 compaction scenarios, all against the real binary with a
// deterministic settings profile: reserveTokens 400 + keepRecentTokens 200
// (settings.json compaction block — keys verified at core/settings_types.go)
// and the harness model's contextWindow 32000.
//
//   Manual:    RPC compact → the scripted server receives the summarize call
//              (<conversation> + [User]:/[Assistant]: markers + "## Goal",
//              max_completion_tokens = 80% of reserveTokens = 320); the result
//              lands as a compaction entry in the session file and the next
//              turn's request leads with the <summary>-wrapped user message.
//              A second compact errors (TS-exact strings).
//   Auto:      usage chunks drive ShouldCompact (TotalTokens 31701 >
//              32000−400) at agent_end; set_auto_compaction false silences it.
//   Override:  an extension's session_before_compact supplies the compaction
//              ({compaction:{...}}) — no summarize LLM call at all (F-C).
//   Error:     a scripted 500 on the summarize call surfaces on the compaction_end
//              event under the CompactionError wire key (F-A rename pin).

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

const compactionSettings = `{"compaction":{"reserveTokens":400,"keepRecentTokens":200}}`

// assertSummarizeRequest pins the wire shape of the compaction summarize call:
// one system message (SummarizationSystemPrompt) + one user message carrying
// the serialized conversation and the summarization prompt. Script functions
// may only t.Errorf (t.Fatalf would Goexit the HTTP handler goroutine) — the
// caller fails on the response instead.
func assertSummarizeRequest(t *testing.T, body map[string]any) {
	t.Helper()
	msgs, _ := body["messages"].([]any)
	if len(msgs) != 2 {
		t.Errorf("summarize request = %d messages, want system+user; %s", len(msgs), messageDump(body))
		return
	}
	sm, _ := msgs[0].(map[string]any)
	if role, _ := sm["role"].(string); role != "system" ||
		!strings.Contains(flatText(sm), "context summarization assistant") {
		t.Errorf("summarize system message wrong: %s", messageDump(body))
	}
	um, _ := msgs[1].(map[string]any)
	if role, _ := um["role"].(string); role != "user" {
		t.Errorf("summarize second message role = %v, want user", um["role"])
	}
	text := flatText(um)
	for _, marker := range []string{"<conversation>", "[User]: ", "[Assistant]: ", "## Goal"} {
		if !strings.Contains(text, marker) {
			t.Errorf("summarize request missing %q in: %.400s", marker, text)
		}
	}
	if mt, _ := body["max_completion_tokens"].(float64); mt != 320 {
		t.Errorf("summarize max_completion_tokens = %v, want 320 (80%% of reserveTokens 400)", body["max_completion_tokens"])
	}
}

// flatText flattens a wire message's content (string or block array) to text.
func flatText(msg map[string]any) string {
	if s, ok := msg["content"].(string); ok {
		return s
	}
	return lastTextOf(msg)
}

// bodyHasMarker reports whether any message content carries substr.
func bodyHasMarker(body map[string]any, substr string) (bool, string) {
	msgs, _ := body["messages"].([]any)
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		if strings.Contains(flatText(mm), substr) {
			return true, flatText(mm)
		}
	}
	return false, ""
}

// compactionStartCount counts compaction_start events seen so far.
func compactionStartCount(p *rpcProc) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, m := range p.history {
		if m["EventType"] == "compaction_start" {
			n++
		}
	}
	return n
}

func waitCompactionEnd(t *testing.T, p *rpcProc) map[string]any {
	t.Helper()
	m := p.pumpUntil(func(m map[string]any) bool {
		return m["EventType"] == "compaction_end"
	}, 60*time.Second)
	if m == nil {
		t.Fatalf("no compaction_end event; stderr:\n%s", p.stderr.String())
	}
	return m
}

// ============================================================================
// Manual compaction
// ============================================================================

func TestRPCManualCompaction(t *testing.T) {
	sb := newSandbox(t)
	writeSettings(t, sb, compactionSettings)
	// Cut-point design: the LONG message is a USER prompt, assistant replies
	// are small — the backward walk (keepRecentTokens 200 ≈ 800 chars) then
	// crosses the budget AT the second user entry, so the cut lands on a user
	// message (no split turn) and the region before it holds real turns.
	longPrompt := "Q " + longText("manual-question", 2400)
	srv := newLLMServer(t,
		// Turn one: small.
		func(body map[string]any) []string {
			return textChunks("one")
		},
		// Turn two: small reply to the long prompt.
		func(body map[string]any) []string {
			return textChunks("two")
		},
		// The summarize call.
		func(body map[string]any) []string {
			assertSummarizeRequest(t, body)
			return textChunks("E2E_SUMMARY")
		},
		// Post-compact turn: must lead with the wrapped-summary user message.
		func(body map[string]any) []string {
			texts := userTexts(body)
			if !containsText(texts, "The conversation history before this point was compacted into the following summary:") ||
				!containsText(texts, "<summary>\nE2E_SUMMARY") {
				t.Errorf("post-compaction request missing wrapped summary; %s", messageDump(body))
			}
			return textChunks("AFTER-COMPACT")
		})
	writeModelsConfig(t, sb, srv.url())
	extPath := writeExtension(t, sb.projectDir+"/sentinel.txt")

	// Persisted session so the compaction entry can be asserted on disk.
	p := startRPCSession(t, sb, extPath)
	resp := p.request(t, "prompt", map[string]any{"message": "hello compact"}, rpcWait)
	mustSuccess(t, resp, "turn one")
	p.waitAgentEndN(t, 1, 60*time.Second)
	resp = p.request(t, "prompt", map[string]any{"message": longPrompt}, rpcWait)
	mustSuccess(t, resp, "turn two")
	p.waitAgentEndN(t, 2, 60*time.Second)

	st := p.request(t, "get_state", nil, rpcWait)
	sd, _ := st["data"].(map[string]any)
	sessionFile, _ := sd["sessionFile"].(string)
	if sessionFile == "" {
		t.Fatalf("no sessionFile in persisted mode: %v", sd)
	}

	// --- compact ---
	cresp := p.request(t, "compact", nil, 60*time.Second)
	mustSuccess(t, cresp, "compact")
	cd, _ := cresp["data"].(map[string]any)
	if cd == nil {
		t.Fatalf("compact data missing: %v", cresp)
	}
	if s, _ := cd["summary"].(string); s != "E2E_SUMMARY" {
		t.Fatalf("compact summary = %q, want E2E_SUMMARY", cd["summary"])
	}
	if tb, _ := cd["tokensBefore"].(float64); tb <= 0 {
		t.Fatalf("tokensBefore = %v, want > 0", cd["tokensBefore"])
	}
	// firstKeptEntry serializes as the whole SessionEntry object.
	fk, _ := cd["firstKeptEntry"].(map[string]any)
	if fk == nil {
		t.Fatalf("firstKeptEntry missing: %v", cd)
	}
	if id, _ := fk["id"].(string); id == "" {
		t.Fatalf("firstKeptEntry.id empty: %v", fk)
	}

	if m := p.pumpUntil(func(m map[string]any) bool {
		return m["EventType"] == "compaction_start" && m["CompactionReason"] == "manual"
	}, rpcWait); m == nil {
		t.Fatalf("no compaction_start(manual); stderr:\n%s", p.stderr.String())
	}
	end := waitCompactionEnd(t, p)
	if cr, _ := end["CompactionResult"].(map[string]any); cr != nil {
		if s, _ := cr["summary"].(string); s != "E2E_SUMMARY" {
			t.Fatalf("compaction_end result summary = %q", cr["summary"])
		}
	} else {
		t.Fatalf("compaction_end without result: %v", end)
	}

	// The rebuilt context: the summary leads (Go wire: the CompactionSummary
	// message marshals its PascalCase fields — no role key, same convention as
	// the event stream), turn one is gone, the kept tail starts at turn two.
	msgs := p.request(t, "get_messages", nil, rpcWait)
	mb := dataJSON(t, msgs)
	if !strings.Contains(mb, `"Summary":"E2E_SUMMARY"`) {
		t.Fatalf("post-compact get_messages missing the summary message; got: %.800s", mb)
	}
	if strings.Contains(mb, "hello compact") {
		t.Fatalf("summarized turn one still present in the rebuilt context")
	}
	if !strings.Contains(mb, "manual-question") {
		t.Fatalf("kept tail (turn two) missing from the rebuilt context")
	}

	// The session file gained a compaction entry.
	entries := readSessionFile(t, sessionFile)
	if !contains(entryTypes(entries), "compaction") {
		t.Fatalf("session file lacks compaction entry; types=%v", entryTypes(entries))
	}

	// A second compact is refused (TS-exact strings).
	c2 := p.request(t, "compact", nil, 60*time.Second)
	if s, ok := c2["success"].(bool); !ok || s {
		t.Fatalf("second compact succeeded: %v", c2)
	}
	if err, _ := c2["error"].(string); !strings.Contains(err, "Already compacted") {
		t.Fatalf("second compact error = %q, want Already compacted", err)
	}

	// The next turn runs against the rebuilt context.
	resp = p.request(t, "prompt", map[string]any{"message": "next"}, rpcWait)
	mustSuccess(t, resp, "turn three")
	p.waitAgentEndN(t, 3, 60*time.Second)
	last := p.request(t, "get_last_assistant_text", nil, rpcWait)
	if text, _ := last["data"].(map[string]any)["text"].(string); text != "AFTER-COMPACT" {
		t.Fatalf("post-compact text = %q", text)
	}

	p.closeStdin()
	if err := p.waitExit(15 * time.Second); err != nil {
		t.Fatalf("exit: %v; stderr:\n%s", err, p.stderr.String())
	}
}

// ============================================================================
// Auto compaction at the token threshold
// ============================================================================

func TestRPCAutoCompactionThreshold(t *testing.T) {
	sb := newSandbox(t)
	writeSettings(t, sb, compactionSettings)
	// Trigger design: the THRESHOLD is usage-driven (TotalTokens 31701 >
	// 32000−400 on turn three's final chunk); the CUT POINT is estimate-driven
	// (chars/4), so the long message is again the user prompt of turn two —
	// the walk crosses the budget at that user entry (no split turn) and the
	// summarize region holds turn one.
	longPrompt := "Q " + longText("auto-question", 2400)
	srv := newLLMServer(t,
		// Turn one: small, tiny usage.
		func(body map[string]any) []string {
			return usageChunks("one", 100, 50)
		},
		// Turn two: small reply to the long prompt, still-small usage.
		func(body map[string]any) []string {
			return usageChunks("two", 200, 50)
		},
		// Turn three: big usage → threshold fires at agent_end.
		func(body map[string]any) []string {
			return usageChunks("three", 31600, 101)
		},
		// The auto summarize call.
		func(body map[string]any) []string {
			assertSummarizeRequest(t, body)
			return textChunks("E2E_AUTO_SUMMARY")
		},
		// Turn four with auto-compaction disabled: big usage again, no trigger.
		func(body map[string]any) []string {
			return usageChunks("four", 31600, 101)
		})
	writeModelsConfig(t, sb, srv.url())
	extPath := writeExtension(t, sb.projectDir+"/sentinel.txt")

	p := startRPC(t, sb, extPath)

	prompts := []string{"one", longPrompt, "three"}
	for i, msg := range prompts {
		resp := p.request(t, "prompt", map[string]any{"message": msg}, rpcWait)
		mustSuccess(t, resp, fmt.Sprintf("prompt %d", i))
		p.waitAgentEndN(t, i+1, 60*time.Second)
	}

	if m := p.pumpUntil(func(m map[string]any) bool {
		return m["EventType"] == "compaction_start" && m["CompactionReason"] == "threshold"
	}, 60*time.Second); m == nil {
		t.Fatalf("no compaction_start(threshold); stderr:\n%s", p.stderr.String())
	}
	end := waitCompactionEnd(t, p)
	if end["CompactionReason"] != "threshold" {
		t.Fatalf("compaction_end reason = %v", end["CompactionReason"])
	}
	if cr, _ := end["CompactionResult"].(map[string]any); cr != nil {
		if s, _ := cr["summary"].(string); s != "E2E_AUTO_SUMMARY" {
			t.Fatalf("auto summary = %q", cr["summary"])
		}
	} else {
		t.Fatalf("compaction_end without result: %v", end)
	}
	msgs := p.request(t, "get_messages", nil, rpcWait)
	if !strings.Contains(dataJSON(t, msgs), "E2E_AUTO_SUMMARY") {
		t.Fatalf("rebuilt transcript missing auto summary")
	}

	// Disable and confirm a big-usage turn no longer compacts.
	dresp := p.request(t, "set_auto_compaction", map[string]any{"enabled": false}, rpcWait)
	mustSuccess(t, dresp, "set_auto_compaction")
	resp := p.request(t, "prompt", map[string]any{"message": "four"}, rpcWait)
	mustSuccess(t, resp, "prompt four")
	p.waitAgentEndN(t, 4, 60*time.Second)
	if n := compactionStartCount(p); n != 1 {
		t.Fatalf("compaction_start count = %d after disabled auto-compaction, want 1", n)
	}

	p.closeStdin()
	if err := p.waitExit(15 * time.Second); err != nil {
		t.Fatalf("exit: %v; stderr:\n%s", err, p.stderr.String())
	}
}

// ============================================================================
// Extension compaction override (F-C) — the handler supplies the result
// ============================================================================

func writeCompactionOverrideExtension(t *testing.T) string {
	t.Helper()
	src := `export default function (pi) {
  pi.on("session_before_compact", function (event, ctx) {
    var entries = (event && event.branchEntries) || [];
    var last = entries.length ? entries[entries.length - 1] : null;
    var kept = last ? (last.id || last.ID) : "";
    return {
      compaction: {
        summary: "EXT_SUMMARY",
        firstKeptEntryId: kept,
        tokensBefore: 5
      }
    };
  });
}
`
	path := t.TempDir() + "/e2e-compact-ext.ts"
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRPCExtensionCompactionOverride(t *testing.T) {
	sb := newSandbox(t)
	writeSettings(t, sb, compactionSettings)
	srv := newLLMServer(t, func(body map[string]any) []string {
		return textChunks(longText("OVERRIDE-TURN", 2400))
	})
	writeModelsConfig(t, sb, srv.url())
	extPath := writeCompactionOverrideExtension(t)

	p := startRPCSession(t, sb, extPath)
	resp := p.request(t, "prompt", map[string]any{"message": "compact me"}, rpcWait)
	mustSuccess(t, resp, "turn one")
	if p.pumpUntil(func(m map[string]any) bool {
		return m["EventType"] == "agent_end"
	}, 60*time.Second) == nil {
		t.Fatalf("no agent_end; stderr:\n%s", p.stderr.String())
	}

	cresp := p.request(t, "compact", nil, 60*time.Second)
	mustSuccess(t, cresp, "compact")
	cd, _ := cresp["data"].(map[string]any)
	if cd == nil {
		t.Fatalf("compact data missing: %v", cresp)
	}
	if s, _ := cd["summary"].(string); s != "EXT_SUMMARY" {
		t.Fatalf("compact summary = %q, want EXT_SUMMARY (extension override)", cd["summary"])
	}
	if tb, _ := cd["tokensBefore"].(float64); tb != 5 {
		t.Fatalf("tokensBefore = %v, want 5 (extension override)", cd["tokensBefore"])
	}
	waitCompactionEnd(t, p)

	// The override must SKIP the summarize LLM call entirely.
	if n := len(srv.bodies()); n != 1 {
		t.Fatalf("LLM received %d requests, want 1 (no summarize call)", n)
	}
	msgs := p.request(t, "get_messages", nil, rpcWait)
	if !strings.Contains(dataJSON(t, msgs), "EXT_SUMMARY") {
		t.Fatalf("transcript missing EXT_SUMMARY")
	}

	p.closeStdin()
	if err := p.waitExit(15 * time.Second); err != nil {
		t.Fatalf("exit: %v; stderr:\n%s", err, p.stderr.String())
	}
}

// ============================================================================
// Compaction failure surfaces under the CompactionError wire key (F-A)
// ============================================================================

func TestRPCCompactionError(t *testing.T) {
	sb := newSandbox(t)
	writeSettings(t, sb, compactionSettings)
	srv := newLLMServer(t,
		func(body map[string]any) []string {
			return textChunks(longText("ERR-TURN", 2400))
		},
		func(body map[string]any) []string {
			return textChunks("never used — request fails with 500")
		})
	srv.failFrom = 1 // every summarize attempt (incl. the provider's retry) 500s
	writeModelsConfig(t, sb, srv.url())
	extPath := writeExtension(t, sb.projectDir+"/sentinel.txt")

	p := startRPCSession(t, sb, extPath)
	resp := p.request(t, "prompt", map[string]any{"message": "compact will fail"}, rpcWait)
	mustSuccess(t, resp, "turn one")
	if p.pumpUntil(func(m map[string]any) bool {
		return m["EventType"] == "agent_end"
	}, 60*time.Second) == nil {
		t.Fatalf("no agent_end; stderr:\n%s", p.stderr.String())
	}

	cresp := p.request(t, "compact", nil, 60*time.Second)
	if s, ok := cresp["success"].(bool); !ok || s {
		t.Fatalf("compact over a failed summarize succeeded: %v", cresp)
	}

	end := waitCompactionEnd(t, p)
	if aborted, _ := end["CompactionAborted"].(bool); aborted {
		t.Fatalf("a failed summarize is an error, not a cancel: %v", end)
	}
	errText, _ := end["CompactionError"].(string)
	if !strings.Contains(errText, "Compaction failed") {
		t.Fatalf("CompactionError = %q (missing/typo'd wire key?), want the failed-summarize error; event=%v", errText, end)
	}

	p.closeStdin()
	if err := p.waitExit(15 * time.Second); err != nil {
		t.Fatalf("exit: %v; stderr:\n%s", err, p.stderr.String())
	}
}
