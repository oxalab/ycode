package extensions

// F-C part 2 — Emit's session_before_* result capture. The historical Emit
// only ever returned a result for {cancel:true}, so a handler's
// {compaction:{...}} override for session_before_compact was silently dropped
// (the e2e TestRPCExtensionCompactionOverride pins the full JS flow; these
// unit tests pin the capture contract itself at TS runner.ts:680-712 parity).

import (
	"context"
	"testing"
)

func emitTestRunner(t *testing.T, eventType string, handlers ...ExtensionHandler) *ExtensionRunner {
	t.Helper()
	runner := NewExtensionRunner(nil, &ExtensionRuntime{}, "", nil, nil)
	ext := NewExtension("e2e-unit-ext", "e2e-unit-ext", nil)
	ext.Handlers[eventType] = handlers
	runner.extensions = append(runner.extensions, ext)
	return runner
}

func TestEmitCapturesSessionBeforeCompactResult(t *testing.T) {
	runner := emitTestRunner(t, "session_before_compact",
		func(event any, ctx any) (any, error) {
			return map[string]any{
				"compaction": map[string]any{"summary": "EXT_SUMMARY", "tokensBefore": float64(5)},
			}, nil
		})

	res, err := runner.Emit(context.Background(), map[string]any{"type": "session_before_compact"})
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if res == nil {
		t.Fatalf("Emit dropped the session_before_compact result (F-C: override dead)")
	}
	m, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("Emit result type %T, want map", res)
	}
	comp, _ := m["compaction"].(map[string]any)
	if comp == nil || comp["summary"] != "EXT_SUMMARY" {
		t.Fatalf("captured compaction = %v, want summary EXT_SUMMARY", m["compaction"])
	}
}

func TestEmitCapturePerEventType(t *testing.T) {
	handler := func(event any, ctx any) (any, error) {
		return map[string]any{"payload": true}, nil
	}
	// All four session_before_* event types capture.
	for _, et := range []string{"session_before_switch", "session_before_fork", "session_before_compact", "session_before_tree"} {
		runner := emitTestRunner(t, et, handler)
		res, err := runner.Emit(context.Background(), map[string]any{"type": et})
		if err != nil || res == nil {
			t.Fatalf("%s: res=%v err=%v, want the captured result", et, res, err)
		}
	}
	// A non-session_before event does NOT capture — its result is meaningless
	// to the caller (TS returns undefined unless cancel).
	runner := emitTestRunner(t, "session_start", handler)
	if res, _ := runner.Emit(context.Background(), map[string]any{"type": "session_start"}); res != nil {
		t.Fatalf("session_start result leaked: %v, want nil", res)
	}
}

func TestEmitCancelShortCircuits(t *testing.T) {
	called := false
	runner := emitTestRunner(t, "session_before_compact",
		func(event any, ctx any) (any, error) {
			return map[string]any{"cancel": true}, nil
		},
		func(event any, ctx any) (any, error) {
			called = true
			return nil, nil
		})

	res, err := runner.Emit(context.Background(), map[string]any{"type": "session_before_compact"})
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if res == nil {
		t.Fatalf("cancel result not returned")
	}
	if called {
		t.Fatalf("second handler ran after cancel — must short-circuit")
	}
}

func TestEmitHandlerErrorContinues(t *testing.T) {
	runner := emitTestRunner(t, "session_before_compact",
		func(event any, ctx any) (any, error) {
			return nil, context.DeadlineExceeded
		},
		func(event any, ctx any) (any, error) {
			return map[string]any{"compaction": map[string]any{"summary": "SECOND"}}, nil
		})

	res, err := runner.Emit(context.Background(), map[string]any{"type": "session_before_compact"})
	if err != nil {
		t.Fatalf("handler error must not fail Emit: %v", err)
	}
	m, _ := res.(map[string]any)
	comp, _ := m["compaction"].(map[string]any)
	if comp == nil || comp["summary"] != "SECOND" {
		t.Fatalf("handler after an errored handler not captured: %v", res)
	}
}
