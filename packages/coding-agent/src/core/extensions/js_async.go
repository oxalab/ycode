package extensions

// js_async.go — awaiting what extension callables return.
//
// Most pi extensions are written with async functions, so a handler or a tool's
// execute usually hands back a promise. qjs runs promise jobs only inside an
// Eval and every Eval needs j.mu, so Go must NOT hold j.mu while it waits: the
// timers, ctx actions and abort listeners that would settle the promise each
// need an Eval of their own. The contract:
//
//	startCall  — one Eval (j.mu held) calls the pinned fn through __piStart.
//	             A thenable gets .then handlers that report to __piSettled;
//	             the Eval always completes with a STRING, because a promise
//	             completion value would make QJS_Eval await it under j.mu.
//	             Promises that settle within that Eval's own job pump (an
//	             async fn without real waits, `await ctx.ui.confirm()`) are
//	             already settled when it returns.
//	awaitCall  — with j.mu released, waits for the first of: settlement, the
//	             caller's ctx, the runtime closing. A later settlement finds
//	             no registry entry and is dropped.
//
// Timers live here for the same reason: the engine's own setTimeout is serviced
// by the Eval's event loop, which held j.mu for the whole delay. These are Go
// timers whose callback runs in a fresh Eval (the completeAction shape).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/fastschema/qjs"
)

// jsError is an exception or promise rejection from extension code. Error() is
// the bare JS message (what pi shows the model for a failed tool); the stack
// travels separately for error reports.
type jsError struct {
	Message string `json:"message"`
	Stack   string `json:"stack"`
}

func (e *jsError) Error() string {
	if e.Message == "" {
		return "extension threw an error with no message"
	}
	return e.Message
}

// newExtensionError builds the report for a failed callable, carrying the JS
// stack when there is one.
func newExtensionError(path, event string, err error) ExtensionError {
	out := ExtensionError{ExtensionPath: path, Event: event, Error: err.Error()}
	var je *jsError
	if errors.As(err, &je) {
		out.Stack = je.Stack
	}
	return out
}

var errJSRuntimeClosed = errors.New("JSRuntime closed")

type jsCallResult struct {
	value any
	err   error
}

// jsCall is one started callable whose promise has not been collected yet.
type jsCall struct {
	id   int64
	done chan jsCallResult // buffered 1, delivered at most once
	late func(error)       // set for calls nobody waits on: receives a rejection
}

// jsAsyncState holds the pending calls and timers of one runtime. Its mutex may
// be taken while j.mu is held (Go callbacks run inside an Eval), never the
// other way round.
type jsAsyncState struct {
	mu       sync.Mutex
	nextCall int64
	calls    map[int64]*jsCall
	timers   map[int64]*jsTimer
	// noIntervals refuses new and re-armed intervals (see StopIntervals).
	noIntervals bool
	onError     func(ExtensionError)
}

// jsSends is the queue of user messages extensions asked to send.
type jsSends struct {
	mu      sync.Mutex
	idle    *sync.Cond
	queue   []func() error
	running bool
}

type jsTimer struct {
	timer  *time.Timer
	repeat bool
}

// installAsyncShims registers the Go callbacks and the async.js bootstrap.
func (j *JSRuntime) installAsyncShims() error {
	c := j.ctx
	setFuncNoLeak(c, "__piSettled", func(t *qjs.This) (*qjs.Value, error) {
		args := t.Args()
		if len(args) >= 3 {
			j.settleCall(int64(args[0].Int32()), args[1].Bool(), args[2].String())
		}
		return c.NewUndefined(), nil
	})
	setFuncNoLeak(c, "__piTimerStart", func(t *qjs.This) (*qjs.Value, error) {
		args := t.Args()
		if len(args) >= 3 {
			j.startTimer(int64(args[0].Int32()), int64(args[1].Int32()), args[2].Bool())
		}
		return c.NewUndefined(), nil
	})
	setFuncNoLeak(c, "__piTimerStop", func(t *qjs.This) (*qjs.Value, error) {
		if args := t.Args(); len(args) >= 1 {
			j.stopTimer(int64(args[0].Int32()))
		}
		return c.NewUndefined(), nil
	})
	v, err := c.Eval("async.js", qjs.Code(`(function(){
		function describe(err) {
			var isObj = err !== null && typeof err === "object";
			var message = isObj && err.message !== undefined ? String(err.message) : String(err);
			var stack = isObj && err.stack ? String(err.stack) : "";
			return JSON.stringify({ message: message, stack: stack });
		}
		function encode(v) {
			var s = JSON.stringify(v);
			return s === undefined ? "" : s;
		}
		// Returns "p" (a promise; __piSettled reports it), "e" + error JSON,
		// or "v" + result JSON ("v" alone for undefined).
		globalThis.__piStart = function (callId, handle, args) {
			try {
				var ret = globalThis.__piFire(handle, args);
				if (ret && typeof ret.then === "function") {
					ret.then(function (v) {
						var s;
						try { s = encode(v); }
						catch (e) { globalThis.__piSettled(callId, false, describe(e)); return; }
						globalThis.__piSettled(callId, true, s);
					}, function (e) {
						globalThis.__piSettled(callId, false, describe(e));
					});
					return "p";
				}
				return "v" + encode(ret);
			} catch (e) {
				return "e" + describe(e);
			}
		};
		var timers = {};
		var nextTimer = 1;
		function schedule(fn, ms, args, repeat) {
			if (typeof fn !== "function") throw new TypeError("timer callback must be a function");
			var delay = Number(ms);
			if (!(delay >= 1)) delay = 1;
			if (delay > 2147483647) delay = 1;
			delay = Math.floor(delay);
			var id = nextTimer++;
			timers[id] = { fn: fn, args: args, delay: delay, repeat: repeat };
			globalThis.__piTimerStart(id, delay, repeat);
			var handle = {
				ref: function () { return handle; },
				unref: function () { return handle; },
				hasRef: function () { return true; },
			};
			handle[Symbol.toPrimitive] = function () { return id; };
			return handle;
		}
		function clear(handle) {
			if (handle === undefined || handle === null) return;
			var id = Number(handle);
			if (!timers[id]) return;
			delete timers[id];
			globalThis.__piTimerStop(id);
		}
		globalThis.setTimeout = function (fn, ms, ...args) { return schedule(fn, ms, args, false); };
		globalThis.setInterval = function (fn, ms, ...args) { return schedule(fn, ms, args, true); };
		globalThis.clearTimeout = clear;
		globalThis.clearInterval = clear;
		// Returns "" or the error JSON. An interval is re-armed after its
		// callback, so a slow callback cannot stack up.
		globalThis.__piTimerFire = function (id) {
			var t = timers[id];
			if (!t) return "";
			if (!t.repeat) delete timers[id];
			var failure = "";
			try {
				var ret = t.args.length ? t.fn(...t.args) : t.fn();
				if (ret && typeof ret.then === "function") {
					ret.then(undefined, function (e) { globalThis.__piSettled(-1, false, describe(e)); });
				}
			} catch (e) { failure = describe(e); }
			if (t.repeat && timers[id]) globalThis.__piTimerStart(id, t.delay, true);
			return failure;
		};
	})();`), qjs.TypeGlobal())
	if v != nil {
		v.Free()
	}
	return err
}

// sendInBackground runs a pi.sendUserMessage call off the JS thread. The call
// is made inside an Eval, with j.mu held, but delivering the message runs a
// whole agent turn whose events need j.mu. Sends keep their order.
func (j *JSRuntime) sendInBackground(fn func() error) {
	s := &j.sends
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.idle == nil {
		s.idle = sync.NewCond(&s.mu)
	}
	s.queue = append(s.queue, fn)
	if s.running {
		return
	}
	s.running = true
	go func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for len(s.queue) > 0 {
			next := s.queue[0]
			s.queue = s.queue[1:]
			s.mu.Unlock()
			if err := recovered(next); err != nil {
				j.reportError("", "sendUserMessage", err)
			}
			s.mu.Lock()
		}
		s.running = false
		s.idle.Broadcast()
	}()
}

// WaitForSends blocks until every pi.sendUserMessage call made so far has been
// delivered and its turn has finished.
func (j *JSRuntime) WaitForSends() {
	s := &j.sends
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.running {
		s.idle.Wait()
	}
}

// recovered turns a panic (a session replaced in the meantime) into an error.
func recovered(fn func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("%v", p)
		}
	}()
	return fn()
}

// SetErrorHandler wires the sink for failures nobody is waiting on: a command
// or shortcut that rejects after it returned, and errors thrown by timers.
func (j *JSRuntime) SetErrorHandler(fn func(ExtensionError)) {
	j.async.mu.Lock()
	j.async.onError = fn
	j.async.mu.Unlock()
}

// ReportSessionCallbackError reports a withSession callback that rejected after
// it returned.
func (j *JSRuntime) ReportSessionCallbackError(err error) {
	j.reportError("withSession", "command", err)
}

// reportError hands err to the error sink on its own goroutine: callers may be
// inside an Eval, and a listener is free to call back into the runtime.
func (j *JSRuntime) reportError(path, event string, err error) {
	j.async.mu.Lock()
	fn := j.async.onError
	j.async.mu.Unlock()
	if fn != nil {
		go fn(newExtensionError(path, event, err))
	}
}

func parseJSError(payload string) error {
	e := &jsError{}
	if err := json.Unmarshal([]byte(payload), e); err != nil {
		e.Message = payload
	}
	return e
}

func parseJSResult(payload string) any {
	if payload == "" {
		return nil
	}
	var out any
	if err := json.Unmarshal([]byte(payload), &out); err != nil {
		return payload
	}
	return out
}

// settleCall delivers a promise's outcome. Runs inside an Eval; never blocks.
func (j *JSRuntime) settleCall(id int64, ok bool, payload string) {
	if id < 0 { // a timer callback's own promise; only rejections arrive here
		j.reportError("", "timer", parseJSError(payload))
		return
	}
	call := j.forgetCall(id)
	if call == nil {
		return // cancelled, or already delivered
	}
	res := jsCallResult{}
	if ok {
		res.value = parseJSResult(payload)
	} else {
		res.err = parseJSError(payload)
		if call.late != nil {
			call.late(res.err)
		}
	}
	call.done <- res
}

func (j *JSRuntime) forgetCall(id int64) *jsCall {
	j.async.mu.Lock()
	defer j.async.mu.Unlock()
	call := j.async.calls[id]
	delete(j.async.calls, id)
	return call
}

// failPendingCalls ends every wait with err. Used when the runtime is poisoned:
// no further Eval can settle the promises.
func (j *JSRuntime) failPendingCalls(err error) {
	j.async.mu.Lock()
	calls := j.async.calls
	j.async.calls = nil
	j.async.mu.Unlock()
	for _, call := range calls {
		call.done <- jsCallResult{err: err}
	}
}

// startCall runs a pinned callable with the given JS argument-array expression.
// A plain result, a throw, or a promise that settled during the Eval comes back
// as (nil, value, err); a pending promise as a non-nil *jsCall. Caller holds
// j.mu.
func (j *JSRuntime) startCall(handle int64, argsExpr string) (*jsCall, any, error) {
	if j.poisoned {
		return nil, nil, errPoisonedRuntime
	}
	j.async.mu.Lock()
	j.async.nextCall++
	call := &jsCall{id: j.async.nextCall, done: make(chan jsCallResult, 1)}
	if j.async.calls == nil {
		j.async.calls = make(map[int64]*jsCall)
	}
	j.async.calls[call.id] = call
	j.async.mu.Unlock()

	var out string
	err := j.safeCall(func() error {
		v, err := j.ctx.Eval("start.js", qjs.Code(fmt.Sprintf(`(function(){
			return globalThis.__piStart(%d, %d, %s);
		})()`, call.id, handle, argsExpr)), qjs.TypeGlobal())
		if err != nil {
			return err
		}
		if v != nil {
			out = v.String()
			v.Free()
		}
		return nil
	})
	if err != nil {
		j.forgetCall(call.id)
		return nil, nil, fmt.Errorf("fire: %w", err)
	}
	switch {
	case out == "p":
		select {
		case res := <-call.done:
			return nil, res.value, res.err
		default:
			return call, nil, nil
		}
	case len(out) > 0 && out[0] == 'v':
		j.forgetCall(call.id)
		return nil, parseJSResult(out[1:]), nil
	case len(out) > 0 && out[0] == 'e':
		j.forgetCall(call.id)
		return nil, nil, parseJSError(out[1:])
	default:
		j.forgetCall(call.id)
		return nil, nil, fmt.Errorf("fire: unexpected result %q", out)
	}
}

// awaitCall waits for a pending call. Caller must NOT hold j.mu.
func (j *JSRuntime) awaitCall(ctx context.Context, call *jsCall) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var stopErr error
	select {
	case res := <-call.done:
		return res.value, res.err
	case <-ctx.Done():
		stopErr = ctx.Err()
	case <-j.quit:
		stopErr = errJSRuntimeClosed
	}
	if j.forgetCall(call.id) == nil {
		// Settled in the same instant: its result is here or about to be.
		res := <-call.done
		return res.value, res.err
	}
	return nil, stopErr
}

// detachCall lets a pending call finish on its own; onError (may be nil) hears
// about a later rejection. Caller holds j.mu, so the call cannot settle between
// startCall and here.
func (j *JSRuntime) detachCall(call *jsCall, onError func(error)) {
	j.async.mu.Lock()
	call.late = onError
	j.async.mu.Unlock()
}

// startTimer arms (or re-arms) timer id. Runs inside an Eval; never blocks.
func (j *JSRuntime) startTimer(id, delayMs int64, repeat bool) {
	select {
	case <-j.quit:
		return
	default:
	}
	j.async.mu.Lock()
	defer j.async.mu.Unlock()
	if repeat && j.async.noIntervals {
		return
	}
	if j.async.timers == nil {
		j.async.timers = make(map[int64]*jsTimer)
	}
	j.async.timers[id] = &jsTimer{
		timer:  time.AfterFunc(time.Duration(delayMs)*time.Millisecond, func() { j.fireTimer(id) }),
		repeat: repeat,
	}
}

func (j *JSRuntime) stopTimer(id int64) {
	j.async.mu.Lock()
	defer j.async.mu.Unlock()
	if t := j.async.timers[id]; t != nil {
		t.timer.Stop()
		delete(j.async.timers, id)
	}
}

// stopTimers stops the runtime's timers: all of them, or only the repeating
// ones. JS keeps the callback entries, which is harmless — nothing fires them.
func (j *JSRuntime) stopTimers(onlyRepeating bool) {
	j.async.mu.Lock()
	defer j.async.mu.Unlock()
	j.async.noIntervals = true
	for id, t := range j.async.timers {
		if onlyRepeating && !t.repeat {
			continue
		}
		t.timer.Stop()
		delete(j.async.timers, id)
	}
}

// StopIntervals stops every setInterval. The session calls it on disposal: a
// replaced session's extensions are loaded afresh, and nothing else would ever
// end the old copy's intervals. One-shot timers are left alone, since a
// withSession callback of the old extension may still be waiting on one.
func (j *JSRuntime) StopIntervals() { j.stopTimers(true) }

// fireTimer runs a due timer's callback in a fresh Eval.
func (j *JSRuntime) fireTimer(id int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.async.mu.Lock()
	_, live := j.async.timers[id]
	delete(j.async.timers, id)
	j.async.mu.Unlock()
	if !live || j.rt == nil || j.poisoned {
		return
	}
	var failure string
	err := j.safeCall(func() error {
		v, err := j.ctx.Eval("timer.js", qjs.Code(fmt.Sprintf(`globalThis.__piTimerFire(%d)`, id)), qjs.TypeGlobal())
		if err != nil {
			return err
		}
		if v != nil {
			failure = v.String()
			v.Free()
		}
		return nil
	})
	if err != nil {
		j.reportError("", "timer", err)
	} else if failure != "" {
		j.reportError("", "timer", parseJSError(failure))
	}
}
