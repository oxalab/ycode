package e2e

// Regression test for two abort-path findings:
//
//   F-K: the Prompt path skipped the loop-entry steering poll
//       (createLoopConfig(true) hardcoded), so a steer that survived an abort
//       was delivered one LLM round late — TS passes skipInitialSteeringPoll
//       only on the Continue path (agent.ts:347). Pinned by the second turn's
//       request carrying STEER-SURVIVOR.
//   F-L: an aborted run emitted agent_end TWICE (the loop's stream-error /
//       aborted-stop paths emitted agent_end AND returned nil, so the
//       RunAgentLoop boundary emitted a second one; TS emits exactly one per
//       run — agent.ts:487 owns it). Pinned by the exactly-one assert below.

import (
	"testing"
	"time"
)

func TestRPCPromptAfterAbort(t *testing.T) {
	sb := newSandbox(t)
	srv := newLLMServer(t,
		func(body map[string]any) []string {
			time.Sleep(4 * time.Second) // the aborted turn; long enough that the
			// abort reliably lands mid-flight even under heavy machine load
			return textChunks("never seen")
		},
		func(body map[string]any) []string {
			return textChunks("SECOND-OK")
		})
	writeModelsConfig(t, sb, srv.url())
	extPath := writeExtension(t, sb.projectDir+"/sentinel.txt")

	p := startRPC(t, sb, extPath)
	p.send(map[string]any{"id": "ab-1", "type": "prompt", "message": "slow turn"})
	if resp := p.waitResponse("ab-1", rpcWait); resp == nil {
		t.Fatalf("no preflight; stderr:\n%s", p.stderr.String())
	}
	// Steer mid-stream (the request is in flight; no drain point before its
	// 1.2s response), so the steer survives the abort.
	deadline := time.Now().Add(rpcWait)
	for len(srv.bodies()) < 1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	p.send(map[string]any{"type": "steer", "message": "STEER-SURVIVOR"})
	time.Sleep(200 * time.Millisecond)
	p.send(map[string]any{"type": "abort"})
	// The aborted run settles: its turn_end + agent_end — exactly ONE end
	// (F-L regression; the double-emission bug fired agent_end twice). The
	// settle window MUST drain the stream (waitEventN pumps p.lines into
	// history) — a countEvents-only poll misses events still sitting in the
	// channel buffer.
	agentEnd := func(m map[string]any) bool { return m["EventType"] == "agent_end" }
	if !p.waitEventN(func(m map[string]any) bool { return m["EventType"] == "turn_end" }, 1, rpcWait) {
		t.Fatalf("no turn_end after abort")
	}
	if !p.waitEventN(agentEnd, 1, rpcWait) {
		t.Fatalf("no agent_end after abort")
	}
	p.waitEventN(agentEnd, 2, 2*time.Second) // drain 2s; false = settled with one
	if n := p.countEvents(agentEnd); n > 1 {
		t.Fatalf("aborted run emitted agent_end %d times, want exactly 1 (F-L)", n)
	}
	// Settled — prompt again; the entry drain must deliver the surviving steer.
	st := p.request(t, "get_state", nil, rpcWait)
	if sd, _ := st["data"].(map[string]any); sd != nil {
		if n, _ := sd["pendingMessageCount"].(float64); n != 1 {
			t.Fatalf("pendingMessageCount after abort = %v, want 1", sd["pendingMessageCount"])
		}
	}
	r2 := p.request(t, "prompt", map[string]any{"message": "second"}, rpcWait)
	mustSuccess(t, r2, "prompt after abort")
	deadline2 := time.Now().Add(15 * time.Second)
	for len(srv.bodies()) < 2 && time.Now().Before(deadline2) {
		time.Sleep(20 * time.Millisecond)
	}
	if len(srv.bodies()) < 2 {
		t.Fatalf("second prompt made NO LLM request (bodies=%d) — resume-with-queued-steer hangs; stderr:\n%s", len(srv.bodies()), p.stderr.String())
	}
	if !containsText(userTexts(srv.bodies()[1]), "STEER-SURVIVOR") {
		t.Fatalf("second request missing the surviving steer; %s", messageDump(srv.bodies()[1]))
	}
	last := p.request(t, "get_last_assistant_text", nil, rpcWait)
	if text, _ := last["data"].(map[string]any)["text"].(string); text != "SECOND-OK" {
		t.Fatalf("post-abort turn text = %q, want SECOND-OK", text)
	}
	p.closeStdin()
	if err := p.waitExit(15 * time.Second); err != nil {
		t.Fatalf("exit: %v; stderr:\n%s", err, p.stderr.String())
	}
}
