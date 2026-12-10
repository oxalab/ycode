package e2e

// Roadmap E2 lifecycle scenarios:
//
//   S7 steering/follow-up: queue two steers and a follow-up while a tool turn
//      is streaming; one-at-a-time draining delivers each steer on its own LLM
//      round and the follow-up only when the agent would otherwise stop.
//      Also pins the TS abort contract: abort does NOT clear queues
//      (agent-session.ts clearQueue is TUI-only), so the pending count stays
//      and the next prompt's entry poll (F-K) delivers the message; the
//      aborted run emits exactly ONE agent_end (F-L); the queue-time
//      queue_update snapshot is atomic with the queue op (F-M).
//   S10 RPC edge commands: unknown command, the two honest "not yet supported"
//      stubs, set_session_name (event + state), get_session_stats, bash.

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// userTexts returns every user message's flat text from a request body.
// Content may be a block array (live messages) or a plain string (messages
// decoded from the session JSONL marshal differently).
func userTexts(body map[string]any) []string {
	msgs, _ := body["messages"].([]any)
	var out []string
	for _, m := range msgs {
		mm, ok := m.(map[string]any)
		if !ok || mm["role"] != "user" {
			continue
		}
		out = append(out, flatText(mm))
	}
	return out
}

func containsText(list []string, substr string) bool {
	for _, s := range list {
		if strings.Contains(s, substr) {
			return true
		}
	}
	return false
}

// ============================================================================
// S7 — steering + follow-up: one-at-a-time delivery, follow-up at stop,
// abort preserves the queue (TS parity)
// ============================================================================

func TestRPCSteerFollowUp(t *testing.T) {
	sb := newSandbox(t)
	srv := newLLMServer(t,
		// req1: tool call round. sleepMs holds the tool in flight so the steers
		// (queued by the test right after tool_execution_start) are processed
		// BEFORE the tool finishes and the post-tool steering poll runs — a
		// millisecond tool can finish before the commands arrive, legitimately
		// leaving req2 steer-less (observed as a -count=3 flake).
		func(body map[string]any) []string {
			return toolCallChunks("call_s7_1", "e2e_tool", `{"target":"s7","sleepMs":800}`)
		},
		// req2: carries the tool result AND steer#1 — steering is drained after
		// the tool calls finish, before the next LLM call (TS agent-loop
		// semantics; one-at-a-time ⇒ exactly one steer here).
		func(body map[string]any) []string {
			if len(toolResultMessages(body)) == 0 {
				t.Errorf("req2 has no tool result; %s", messageDump(body))
			}
			if !containsText(userTexts(body), "STEER-ONE") {
				t.Errorf("req2 missing STEER-ONE; %s", messageDump(body))
			}
			if containsText(userTexts(body), "STEER-TWO") {
				t.Errorf("req2 carries STEER-TWO (one-at-a-time violated); %s", messageDump(body))
			}
			return textChunks("ROUND2")
		},
		// req3: steer#2 (the next drain point).
		func(body map[string]any) []string {
			if !containsText(userTexts(body), "STEER-TWO") {
				t.Errorf("req3 missing STEER-TWO; %s", messageDump(body))
			}
			return textChunks("ROUND3")
		},
		// req4: the follow-up only arrives when the agent would otherwise stop —
		// its round is the run's last, so its text is the FINAL text.
		func(body map[string]any) []string {
			if !containsText(userTexts(body), "FOLLOW-UP") {
				t.Errorf("req4 missing FOLLOW-UP; %s", messageDump(body))
			}
			return textChunks("FINAL")
		},
		// req5: the "slow again" turn — a DELAYED PLAIN response (no tool, so
		// there is no after-tool-calls drain point) while we steer + abort.
		// 4s: the abort must reliably land mid-flight even under load — if the
		// response completed first, the post-turn poll would drain the steer
		// and the pending==1 assert would flake.
		func(body map[string]any) []string {
			time.Sleep(4 * time.Second)
			return textChunks("SLOW-ROUND")
		})
	writeModelsConfig(t, sb, srv.url())
	extPath := writeExtension(t, sb.projectDir+"/sentinel.txt")

	p := startRPC(t, sb, extPath)
	p.send(map[string]any{"id": "s7-prompt", "type": "prompt", "message": "start the s7 turn"})
	if resp := p.waitResponse("s7-prompt", rpcWait); resp == nil {
		t.Fatalf("no preflight response; stderr:\n%s", p.stderr.String())
	}
	// Queue ONLY once the tool is executing: the loop-entry drain is long past,
	// and the next drain point is after the tool-result round. Queueing at
	// preflight would race the entry drain (steers consumed before req1).
	if p.pumpUntil(func(m map[string]any) bool {
		return m["EventType"] == "tool_execution_start"
	}, rpcWait) == nil {
		t.Fatalf("no tool_execution_start; stderr:\n%s", p.stderr.String())
	}
	p.send(map[string]any{"type": "steer", "message": "STEER-ONE"})
	p.send(map[string]any{"type": "steer", "message": "STEER-TWO"})
	p.send(map[string]any{"type": "follow_up", "message": "FOLLOW-UP"})

	// queue_update events fire per queueSteer/queueFollowUp with the session
	// slices (PascalCase wire keys, no tags). Exact multi-item snapshots are
	// racy (each steer can be drained + reconciled before the next queues), so
	// assert per-message visibility; the one-at-a-time delivery order is proven
	// by the request asserts below.
	if qu := p.pumpUntil(func(m map[string]any) bool {
		return m["EventType"] == "queue_update" &&
			strings.Contains(fmt.Sprintf("%v", m["Steering"]), "STEER-ONE")
	}, rpcWait); qu == nil {
		t.Fatalf("no queue_update with STEER-ONE; stderr:\n%s", p.stderr.String())
	}
	if qu := p.pumpUntil(func(m map[string]any) bool {
		return m["EventType"] == "queue_update" &&
			strings.Contains(fmt.Sprintf("%v", m["FollowUp"]), "FOLLOW-UP")
	}, rpcWait); qu == nil {
		t.Fatalf("no queue_update with FOLLOW-UP; stderr:\n%s", p.stderr.String())
	}

	// get_state reports the pending count (TS: steering+followUp lengths).
	st := p.request(t, "get_state", nil, rpcWait)
	mustSuccess(t, st, "get_state")
	if sd, _ := st["data"].(map[string]any); sd != nil {
		if n, _ := sd["pendingMessageCount"].(float64); n != 3 {
			t.Fatalf("pendingMessageCount = %v, want 3", sd["pendingMessageCount"])
		}
	}

	// Wait for the whole run.
	if p.pumpUntil(func(m map[string]any) bool {
		return m["EventType"] == "agent_end"
	}, 90*time.Second) == nil {
		t.Fatalf("no agent_end; stderr:\n%s", p.stderr.String())
	}

	// F-B pin: after delivery every queue is drained — count back to 0.
	st = p.request(t, "get_state", nil, rpcWait)
	if sd, _ := st["data"].(map[string]any); sd != nil {
		if n, _ := sd["pendingMessageCount"].(float64); n != 0 {
			t.Fatalf("pendingMessageCount after delivery = %v, want 0", sd["pendingMessageCount"])
		}
	}
	last := p.request(t, "get_last_assistant_text", nil, rpcWait)
	text, _ := last["data"].(map[string]any)["text"].(string)
	if text != "FINAL" {
		t.Fatalf("final text = %q, want FINAL", text)
	}

	// --- abort preserves the queue (TS parity; clearQueue is TUI-only) ---
	p.send(map[string]any{"id": "s7-slow", "type": "prompt", "message": "slow again"})
	if resp := p.waitResponse("s7-slow", rpcWait); resp == nil {
		t.Fatalf("no preflight for slow turn; stderr:\n%s", p.stderr.String())
	}
	// Wait until the slow request is IN FLIGHT at the server (idx 4: the first
	// run consumed four; the loop-entry drain has run and there is no drain
	// point before its 1.5s response), then steer — the message cannot be
	// delivered before the abort lands.
	deadline := time.Now().Add(rpcWait)
	for len(srv.bodies()) < 5 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if len(srv.bodies()) < 5 {
		t.Fatalf("slow request never reached the server")
	}
	p.send(map[string]any{"type": "steer", "message": "STEER-QUEUED-ABORT"})
	time.Sleep(300 * time.Millisecond)
	turnEndsBefore := p.countEvents(func(m map[string]any) bool {
		return m["EventType"] == "turn_end"
	})
	p.send(map[string]any{"type": "abort"})
	// The aborted round still settles with its own turn_end.
	if !p.waitEventN(func(m map[string]any) bool {
		return m["EventType"] == "turn_end"
	}, turnEndsBefore+1, rpcWait) {
		t.Fatalf("no turn_end after abort; stderr:\n%s", p.stderr.String())
	}

	// The queued steer survives the abort (pendingMessageCount stays 1) and is
	// delivered by the NEXT prompt's entry drain.
	st = p.request(t, "get_state", nil, rpcWait)
	if sd, _ := st["data"].(map[string]any); sd != nil {
		if n, _ := sd["pendingMessageCount"].(float64); n != 1 {
			t.Fatalf("pendingMessageCount after abort = %v, want 1 (TS keeps the queue)", sd["pendingMessageCount"])
		}
	}
	// The ABORTED run still settles with its own agent_end — exactly ONE
	// (count-based, never a stale-history match) — wait it out before
	// resuming, or it would be misattributed to the resume run. The settle
	// window drains the stream (waitEventN), so a double emission (F-L) is
	// actually recorded before the count assert.
	agentEnd := func(m map[string]any) bool { return m["EventType"] == "agent_end" }
	if !p.waitEventN(agentEnd, 2, rpcWait) {
		t.Fatalf("no agent_end for the aborted run")
	}
	p.waitEventN(agentEnd, 3, 2*time.Second) // drain 2s; false = runs settled singly
	if n := p.countEvents(agentEnd); n > 2 {
		t.Fatalf("aborted run emitted agent_end %d times total, want 2 (run 1 + run 2, F-L)", n)
	}
	srv2ScriptIdx := len(srv.bodies())
	agentEndsBefore := p.countEvents(func(m map[string]any) bool {
		return m["EventType"] == "agent_end"
	})
	p.request(t, "prompt", map[string]any{"message": "resume work"}, rpcWait)
	// The resume run must produce its OWN agent_end (count-based) — its entry
	// poll (F-K fix) delivers the surviving steer, then the LLM round runs.
	if !p.waitEventN(func(m map[string]any) bool {
		return m["EventType"] == "agent_end"
	}, agentEndsBefore+1, 90*time.Second) {
		t.Fatalf("resume run produced no agent_end")
	}
	bodies := srv.bodies()
	if srv2ScriptIdx >= len(bodies) {
		t.Fatalf("no request after resume prompt; got %d bodies", len(bodies))
	}
	// Script exhausted → the clean-stop response; assert the request carried
	// BOTH the resumed prompt and the queued steer.
	foundPrompt, foundSteer := false, false
	for _, b := range bodies[srv2ScriptIdx:] {
		texts := userTexts(b)
		if containsText(texts, "resume work") {
			foundPrompt = true
			if !containsText(texts, "STEER-QUEUED-ABORT") {
				t.Fatalf("resume request missing the surviving steer; %s", messageDump(b))
			}
			foundSteer = true
		}
	}
	if !foundPrompt || !foundSteer {
		t.Fatalf("resume request not found (prompt=%v steer=%v)", foundPrompt, foundSteer)
	}

	if errs := p.extensionErrors(); len(errs) > 0 {
		t.Fatalf("extension_error lines: %v", errs)
	}
	p.closeStdin()
	if err := p.waitExit(15 * time.Second); err != nil {
		t.Fatalf("exit: %v; stderr:\n%s", err, p.stderr.String())
	}
}

// ============================================================================
// S10 — RPC edge commands
// ============================================================================

func TestRPCMiscCommands(t *testing.T) {
	sb := newSandbox(t)
	srv := newLLMServer(t, func(body map[string]any) []string {
		return textChunks("hi from the model")
	})
	writeModelsConfig(t, sb, srv.url())
	extPath := writeExtension(t, sb.projectDir+"/sentinel.txt")

	p := startRPC(t, sb, extPath)

	// Unknown command: TS-shaped error — the reply carries NO id (empty), so
	// correlate on the command field instead of the id.
	p.send(map[string]any{"id": "unk-1", "type": "definitely-not-a-command"})
	resp := p.pumpUntil(func(m map[string]any) bool {
		return m["type"] == "response" && m["command"] == "definitely-not-a-command"
	}, rpcWait)
	if resp == nil {
		t.Fatalf("no response to unknown command; stderr:\n%s", p.stderr.String())
	}
	if s, ok := resp["success"].(bool); ok && s {
		t.Fatalf("unknown command succeeded: %v", resp)
	}
	if err, _ := resp["error"].(string); !strings.Contains(err, "Unknown command") {
		t.Fatalf("unknown command error = %q", err)
	}

	// Honest stubs (documented in-file): always error.
	for _, cmd := range []string{"set_auto_retry", "get_fork_messages"} {
		resp = p.request(t, cmd, map[string]any{"enabled": true}, rpcWait)
		if s, ok := resp["success"].(bool); ok && s {
			t.Fatalf("%s unexpectedly succeeded", cmd)
		}
		if err, _ := resp["error"].(string); !strings.Contains(err, "not yet supported") {
			t.Fatalf("%s error = %q, want the not-yet-supported stub", cmd, err)
		}
	}

	// One small turn so the stats have content.
	tresp := p.request(t, "prompt", map[string]any{"message": "stats turn"}, rpcWait)
	mustSuccess(t, tresp, "prompt stats")
	if p.pumpUntil(func(m map[string]any) bool {
		return m["EventType"] == "agent_end"
	}, 60*time.Second) == nil {
		t.Fatalf("no agent_end for stats turn; stderr:\n%s", p.stderr.String())
	}

	// set_session_name: event + state.
	nresp := p.request(t, "set_session_name", map[string]any{"name": "E2E-NAME"}, rpcWait)
	mustSuccess(t, nresp, "set_session_name")
	if m := p.pumpUntil(func(m map[string]any) bool {
		return m["EventType"] == "session_info_changed" && m["SessionName"] == "E2E-NAME"
	}, rpcWait); m == nil {
		t.Fatalf("no session_info_changed event; stderr:\n%s", p.stderr.String())
	}
	st := p.request(t, "get_state", nil, rpcWait)
	if sd, _ := st["data"].(map[string]any); sd != nil {
		if name, _ := sd["sessionName"].(string); name != "E2E-NAME" {
			t.Fatalf("sessionName = %q, want E2E-NAME", sd["sessionName"])
		}
	}
	// Empty name is rejected.
	if eresp := p.request(t, "set_session_name", map[string]any{"name": "  "}, rpcWait); func() bool {
		s, ok := eresp["success"].(bool)
		return ok && s
	}() {
		t.Fatalf("empty set_session_name succeeded: %v", eresp)
	}

	// get_session_stats: counts reflect the one turn.
	stats := p.request(t, "get_session_stats", nil, rpcWait)
	mustSuccess(t, stats, "get_session_stats")
	sd, _ := stats["data"].(map[string]any)
	if sd == nil {
		t.Fatalf("get_session_stats data missing: %v", stats)
	}
	if um, _ := sd["userMessages"].(float64); um != 1 {
		t.Fatalf("userMessages = %v, want 1", sd["userMessages"])
	}
	if am, _ := sd["assistantMessages"].(float64); am != 1 {
		t.Fatalf("assistantMessages = %v, want 1", sd["assistantMessages"])
	}

	// bash: real shell (Git Bash via the ProgramFiles anchor — bash is a hard
	// requirement, never cmd.exe).
	bresp := p.request(t, "bash", map[string]any{"command": "echo E2E_BASH_OK"}, rpcWait)
	mustSuccess(t, bresp, "bash")
	bd, _ := bresp["data"].(map[string]any)
	if bd == nil {
		t.Fatalf("bash data missing: %v", bresp)
	}
	if out, _ := bd["output"].(string); !strings.Contains(out, "E2E_BASH_OK") {
		t.Fatalf("bash output = %q, want E2E_BASH_OK", bd["output"])
	}
	if code, _ := bd["exitCode"].(float64); code != 0 {
		t.Fatalf("bash exitCode = %v, want 0", bd["exitCode"])
	}

	if errs := p.extensionErrors(); len(errs) > 0 {
		t.Fatalf("extension_error lines: %v", errs)
	}
	p.closeStdin()
	if err := p.waitExit(15 * time.Second); err != nil {
		t.Fatalf("exit: %v; stderr:\n%s", err, p.stderr.String())
	}
}
