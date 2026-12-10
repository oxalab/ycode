package sdk

// Unit tests for the PendingMessageQueue fixes surfaced by the E2 e2e
// scenarios:
//
//   F-D: Clear() had an empty body — every Clear caller (Agent.Reset
//       included) silently kept the queued messages.
//   F-B: the queue needed Len() so the session's pendingMessageCount could
//       report real totals; the Agent-level accessors are pinned here too.

import (
	"testing"

	llm "ycode/packages/llm/src"
)

func queueMsg(text string) llm.UserMessage {
	return llm.UserMessage{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextContent{Type: "text", Text: text}},
	}
}

func TestPendingMessageQueueLenAndClear(t *testing.T) {
	q := NewPendingMessageQueue(QueueModeOneAtATime)
	if q.Len() != 0 {
		t.Fatalf("fresh queue Len = %d, want 0", q.Len())
	}
	q.Enqueue(queueMsg("one"))
	q.Enqueue(queueMsg("two"))
	if q.Len() != 2 {
		t.Fatalf("Len after two Enqueues = %d, want 2", q.Len())
	}
	if !q.HasItems() {
		t.Fatalf("HasItems = false after Enqueues")
	}

	q.Clear()
	if q.Len() != 0 {
		// F-D regression: the historical empty body left both messages queued.
		t.Fatalf("Len after Clear = %d, want 0 (F-D: Clear must empty the queue)", q.Len())
	}
	if drained := q.Drain(); len(drained) != 0 {
		t.Fatalf("Drain after Clear returned %d messages, want 0", len(drained))
	}
}

func TestPendingMessageQueueDrainOneAtATime(t *testing.T) {
	q := NewPendingMessageQueue(QueueModeOneAtATime)
	q.Enqueue(queueMsg("one"))
	q.Enqueue(queueMsg("two"))

	first := q.Drain()
	if len(first) != 1 || first[0].(llm.UserMessage).Content[0].(llm.TextContent).Text != "one" {
		t.Fatalf("first Drain = %v, want exactly [one]", first)
	}
	if q.Len() != 1 {
		t.Fatalf("Len after first Drain = %d, want 1", q.Len())
	}
	second := q.Drain()
	if len(second) != 1 || second[0].(llm.UserMessage).Content[0].(llm.TextContent).Text != "two" {
		t.Fatalf("second Drain = %v, want exactly [two]", second)
	}
}

func TestAgentQueueAccessors(t *testing.T) {
	a := NewAgent(AgentOptions{})
	if a.SteeringQueueLen() != 0 || a.FollowUpQueueLen() != 0 {
		t.Fatalf("fresh agent queue lens nonzero: %d/%d", a.SteeringQueueLen(), a.FollowUpQueueLen())
	}
	a.Steer(queueMsg("s1"))
	a.Steer(queueMsg("s2"))
	a.FollowUp(queueMsg("f1"))
	if a.SteeringQueueLen() != 2 {
		t.Fatalf("SteeringQueueLen = %d, want 2", a.SteeringQueueLen())
	}
	if a.FollowUpQueueLen() != 1 {
		t.Fatalf("FollowUpQueueLen = %d, want 1", a.FollowUpQueueLen())
	}
	if !a.HasQueuedMessages() {
		t.Fatalf("HasQueuedMessages = false with queued messages")
	}

	// F-D: Reset must actually clear both queues.
	a.Reset()
	if a.SteeringQueueLen() != 0 || a.FollowUpQueueLen() != 0 {
		t.Fatalf("after Reset queue lens = %d/%d, want 0/0 (F-D)", a.SteeringQueueLen(), a.FollowUpQueueLen())
	}
	if a.HasQueuedMessages() {
		t.Fatalf("HasQueuedMessages = true after Reset")
	}
}
