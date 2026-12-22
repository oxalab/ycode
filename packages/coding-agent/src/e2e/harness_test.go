package e2e

// Harness: sandboxes (temp agent dir + project dir), the RPC JSON-lines
// client, and the print-mode runner. Wire shapes hand-verified against
// modes/rpc_types.go (RpcCommand{ID,Type,...} → RpcResponse{ID,Type:"response",
// Command,Success,Error,Data}; extension_ui_request{ID,Method,...} answered by
// extension_ui_response{ID,Value|Confirmed|Cancelled}; notify is
// fire-and-forget) and config/config.go (YCODE_CODING_AGENT_DIR).

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ============================================================================
// Sandbox
// ============================================================================

// sandbox is an isolated environment for one binary run: a temp agent dir
// (YCODE_CODING_AGENT_DIR redirects everything — settings.json, models.json,
// auth.json, sessions) and a temp project cwd.
type sandbox struct {
	agentDir   string
	projectDir string
}

func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	return &sandbox{
		agentDir:   t.TempDir(),
		projectDir: t.TempDir(),
	}
}

// writeModelsConfig points the models.json custom-provider seam at the local
// scripted server. providerConfig shape hand-verified (model_registry.go):
// non-builtin providers with custom models REQUIRE baseUrl + apiKey, and the
// baseUrl is used RAW as the POST endpoint (the full chat-completions URL).
func writeModelsConfig(t *testing.T, sb *sandbox, chatCompletionsURL string) {
	t.Helper()
	cfg := fmt.Sprintf(`{"providers":{"e2e-llm":{"name":"E2E LLM","baseUrl":%q,`+
		`"apiKey":"e2e-key","api":"openai-completions",`+
		`"models":[{"id":"e2e-model","name":"E2E Model","contextWindow":32000,"maxTokens":4096}]}}}`,
		chatCompletionsURL)
	if err := os.WriteFile(filepath.Join(sb.agentDir, "models.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
}

func sandboxEnv(sb *sandbox) []string {
	return append(os.Environ(),
		"YCODE_CODING_AGENT_DIR="+sb.agentDir,
		"YCODE_CODING_AGENT_SESSION_DIR="+filepath.Join(sb.agentDir, "sessions"),
	)
}

// slash converts a path to forward slashes for interpolation into the JS
// fixture (backslashes would need escaping inside JS string literals; every
// Windows API involved accepts forward slashes).
func slash(p string) string { return filepath.ToSlash(p) }

// writeSettings drops a raw settings.json into the sandbox (shape hand-verified
// against core/settings_types.go — e.g.
// {"compaction":{"reserveTokens":400,"keepRecentTokens":200}}).
func writeSettings(t *testing.T, sb *sandbox, rawJSON string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(sb.agentDir, "settings.json"), []byte(rawJSON), 0o644); err != nil {
		t.Fatal(err)
	}
}

// readSessionFile parses a session JSONL file into its records (record 0 is
// the {"type":"session",...} header).
func readSessionFile(t *testing.T, path string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read session file: %v", err)
	}
	var out []map[string]any
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("session file line undecodable: %v (%q)", err, line)
		}
		out = append(out, m)
	}
	if len(out) == 0 || out[0]["type"] != "session" {
		t.Fatalf("session file %s lacks a session header: %d records", path, len(out))
	}
	return out
}

// longText returns deterministic prose of ~n bytes (EstimateTokens = chars/4,
// so ~n/4 estimated tokens — used to steer the compaction cut point).
func longText(tag string, n int) string {
	sentence := fmt.Sprintf("%s: the quick brown fox jumps over the lazy dog repeatedly. ", tag)
	var sb strings.Builder
	for sb.Len() < n {
		sb.WriteString(sentence)
	}
	return strings.TrimSpace(sb.String()[:n])
}

// ============================================================================
// RPC client
// ============================================================================

const rpcWait = 30 * time.Second

// rpcProc is one running `ycode --mode rpc` child with a line-oriented
// client. All waits consume stdout lines into history, so assertions may
// re-scan anything already seen.
type rpcProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	lines  chan string
	stderr syncBuffer

	mu      sync.Mutex
	history []map[string]any

	waitErr error
	exitCh  chan struct{}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startRPC spawns the binary in RPC mode with the e2e extension loaded
// (in-memory session). Extra args are appended verbatim.
func startRPC(t *testing.T, sb *sandbox, extPath string, extraArgs ...string) *rpcProc {
	t.Helper()
	return startRPCArgs(t, sb, extPath, append([]string{"--no-session"}, extraArgs...))
}

// startRPCSession is startRPC WITHOUT --no-session, so the binary persists a
// session file under the sandbox session dir (extras like --session <path>
// select/restore one).
func startRPCSession(t *testing.T, sb *sandbox, extPath string, extraArgs ...string) *rpcProc {
	t.Helper()
	return startRPCArgs(t, sb, extPath, extraArgs)
}

func startRPCArgs(t *testing.T, sb *sandbox, extPath string, extraArgs []string) *rpcProc {
	t.Helper()
	args := append([]string{
		"--mode", "rpc", "--offline",
		"-e", extPath,
		"--model", "e2e-llm/e2e-model",
	}, extraArgs...)
	cmd := exec.Command(binaryPath, args...)
	cmd.Dir = sb.projectDir
	cmd.Env = sandboxEnv(sb)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = &syncBuffer{} // replaced below with our typed buffer

	p := &rpcProc{cmd: cmd, stdin: stdin, lines: make(chan string, 512), exitCh: make(chan struct{})}
	cmd.Stderr = &p.stderr

	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024) // get_messages can be large
		for sc.Scan() {
			p.lines <- sc.Text()
		}
	}()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The exit watcher MUST start after Start (Wait before Start errors
	// "exec: not started" immediately).
	go func() {
		p.waitErr = cmd.Wait()
		close(p.exitCh)
	}()
	t.Cleanup(func() {
		_ = p.stdin.Close()
		select {
		case <-p.exitCh:
		case <-time.After(10 * time.Second):
			_ = p.cmd.Process.Kill()
		}
	})
	return p
}

// send writes one JSON command line to the child's stdin.
func (p *rpcProc) send(v map[string]any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	_, _ = p.stdin.Write(append(b, '\n'))
}

func (p *rpcProc) decode(line string) map[string]any {
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		return map[string]any{"_undecodable": line}
	}
	return m
}

// record appends a decoded line with its reception timestamp (dumpTrace shows
// inter-event gaps; the key is ignored by every predicate).
func (p *rpcProc) record(m map[string]any) {
	m["_t"] = time.Now().Format("15:04:05.000")
	p.mu.Lock()
	p.history = append(p.history, m)
	p.mu.Unlock()
}

// pumpUntil consumes stdout lines (recording them all) until pred matches a
// decoded line or the deadline elapses. Returns the matching line map or nil.
func (p *rpcProc) pumpUntil(pred func(map[string]any) bool, timeout time.Duration) map[string]any {
	deadline := time.Now().Add(timeout)
	for {
		// Re-scan history first (cheap; covers lines consumed by earlier waits).
		p.mu.Lock()
		for _, m := range p.history {
			if pred(m) {
				p.mu.Unlock()
				return m
			}
		}
		p.mu.Unlock()

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil
		}
		select {
		case line, ok := <-p.lines:
			if !ok {
				return nil
			}
			m := p.decode(line)
			p.record(m)
			if pred(m) {
				return m
			}
		case <-time.After(remaining):
			return nil
		}
	}
}

// countEvents counts how many recorded lines satisfy pred.
func (p *rpcProc) countEvents(pred func(map[string]any) bool) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, m := range p.history {
		if pred(m) {
			n++
		}
	}
	return n
}

// waitEventN waits until pred has matched at least n events (counting the
// history, so the ordinal is global). pumpUntil alone matches the FIRST
// historical event — a second `agent_end` wait would return turn one's stale
// event instantly and desync multi-turn scenarios.
func (p *rpcProc) waitEventN(pred func(map[string]any) bool, n int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if p.countEvents(pred) >= n {
			return true
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		select {
		case line, ok := <-p.lines:
			if !ok {
				return p.countEvents(pred) >= n
			}
			m := p.decode(line)
			p.record(m)
		case <-time.After(remaining):
			return p.countEvents(pred) >= n
		}
	}
}

// dumpTrace t.Logs a compact classified view of everything the child printed:
// consecutive identical event kinds collapse to "kind xN" (streaming chunks
// would otherwise flood the log). Diagnostics for hangs/desyncs.
func (p *rpcProc) dumpTrace(t *testing.T, tag string) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	kind := func(m map[string]any) string {
		if et, ok := m["EventType"].(string); ok {
			k := "event:" + et
			if et == "message_end" || et == "message_start" {
				if s, ok := m["Message"].(map[string]any); ok {
					txt := fmt.Sprintf("%v", s["content"])
					if len(txt) > 40 {
						txt = txt[:40]
					}
					k += fmt.Sprintf(" role=%v text≈%q", s["role"], txt)
				}
			}
			return k
		}
		switch m["type"] {
		case "response":
			return fmt.Sprintf("response(id=%v cmd=%v success=%v)", m["id"], m["command"], m["success"])
		default:
			return fmt.Sprintf("line:%v", m["type"])
		}
	}
	var prev string
	n := 0
	first, last := "", ""
	flush := func() {
		if n > 0 {
			if first == last {
				t.Logf("TRACE %s: %s x%d @%s", tag, prev, n, first)
			} else {
				t.Logf("TRACE %s: %s x%d @%s..%s", tag, prev, n, first, last)
			}
		}
	}
	for _, m := range p.history {
		ts, _ := m["_t"].(string)
		k := kind(m)
		if k == prev {
			n++
			last = ts
			continue
		}
		flush()
		prev, n = k, 1
		first, last = ts, ts
	}
	flush()
}

// waitAgentEndN waits for the nth agent_end event of the run.
func (p *rpcProc) waitAgentEndN(t *testing.T, n int, timeout time.Duration) {
	t.Helper()
	if !p.waitEventN(func(m map[string]any) bool {
		return m["EventType"] == "agent_end"
	}, n, timeout) {
		t.Fatalf("no agent_end #%d within %v; stderr:\n%s", n, timeout, p.stderr.String())
	}
}

// waitResponse waits for the RpcResponse with the given request id.
func (p *rpcProc) waitResponse(id string, timeout time.Duration) map[string]any {
	return p.pumpUntil(func(m map[string]any) bool {
		return m["type"] == "response" && m["id"] == id
	}, timeout)
}

// waitNotify waits for an extension_ui_request notify whose Message contains
// substr. Only NEW lines count for a given marker — the caller passes seen
// markers via unique substrings (each scenario asserts distinct markers).
func (p *rpcProc) waitNotify(substr string, timeout time.Duration) map[string]any {
	return p.pumpUntil(func(m map[string]any) bool {
		return m["type"] == "extension_ui_request" && m["method"] == "notify" &&
			strings.Contains(fmt.Sprint(m["message"]), substr)
	}, timeout)
}

// waitUIRequest waits for an extension_ui_request with the given method.
func (p *rpcProc) waitUIRequest(method string, timeout time.Duration) map[string]any {
	return p.pumpUntil(func(m map[string]any) bool {
		return m["type"] == "extension_ui_request" && m["method"] == method
	}, timeout)
}

// respondUI answers an extension_ui_request (input round-trip).
func (p *rpcProc) respondUI(reqID string, fields map[string]any) {
	resp := map[string]any{"type": "extension_ui_response", "id": reqID}
	for k, v := range fields {
		resp[k] = v
	}
	p.send(resp)
}

// extensionErrors returns every extension_error line seen so far.
func (p *rpcProc) extensionErrors() []map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []map[string]any
	for _, m := range p.history {
		if m["type"] == "extension_error" {
			out = append(out, m)
		}
	}
	return out
}

// requestSeq numbers requests. A timestamp isn't unique: the Windows clock ticks
// every ~0.5ms, and a repeated id matches the earlier response in history.
var requestSeq atomic.Int64

// request sends an RPC command and waits for its response.
func (p *rpcProc) request(t *testing.T, cmdType string, fields map[string]any, timeout time.Duration) map[string]any {
	t.Helper()
	id := fmt.Sprintf("req-%s-%d", cmdType, requestSeq.Add(1))
	cmd := map[string]any{"id": id, "type": cmdType}
	for k, v := range fields {
		cmd[k] = v
	}
	p.send(cmd)
	resp := p.waitResponse(id, timeout)
	if resp == nil {
		t.Fatalf("RPC: no response to %s (id %s) within %v; stderr:\n%s",
			cmdType, id, timeout, p.stderr.String())
	}
	return resp
}

func (p *rpcProc) closeStdin() { _ = p.stdin.Close() }

// waitExit waits for the child to exit and returns its error (nil = exit 0).
func (p *rpcProc) waitExit(timeout time.Duration) error {
	select {
	case <-p.exitCh:
		return p.waitErr
	case <-time.After(timeout):
		return fmt.Errorf("binary did not exit within %v", timeout)
	}
}

// ============================================================================
// Print-mode runner
// ============================================================================

type printResult struct {
	stdout string
	stderr string
	code   int
}

// runPrint spawns the binary in print mode (-p) and captures the outcome.
func runPrint(t *testing.T, sb *sandbox, extPath, prompt string, extraArgs ...string) printResult {
	t.Helper()
	args := append([]string{
		"--offline", "--no-session",
		"-e", extPath,
		"--model", "e2e-llm/e2e-model",
		"-p", prompt,
	}, extraArgs...)
	cmd := exec.Command(binaryPath, args...)
	cmd.Dir = sb.projectDir
	cmd.Env = sandboxEnv(sb)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Stdin = nil // non-TTY → print (and -p forces it explicitly)

	// Bounded run: 120s is far beyond any scenario's needs.
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-time.After(120 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("print run exceeded 120s; stderr:\n%s", stderr.String())
	}

	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("print run failed: %v; stderr:\n%s", err, stderr.String())
		}
	}
	return printResult{stdout: stdout.String(), stderr: stderr.String(), code: code}
}

// ============================================================================
// Misc
// ============================================================================

// pollFile waits for path to exist (the exec-sentinel assertions).
func pollFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("file never appeared: %s", path)
}
