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

// startRPC spawns the binary in RPC mode with the e2e extension loaded.
func startRPC(t *testing.T, sb *sandbox, extPath string) *rpcProc {
	t.Helper()
	cmd := exec.Command(binaryPath,
		"--mode", "rpc", "--offline", "--no-session",
		"-e", extPath,
		"--model", "e2e-llm/e2e-model")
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
			p.mu.Lock()
			p.history = append(p.history, m)
			p.mu.Unlock()
			if pred(m) {
				return m
			}
		case <-time.After(remaining):
			return nil
		}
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

// request sends an RPC command and waits for its response.
func (p *rpcProc) request(t *testing.T, cmdType string, fields map[string]any, timeout time.Duration) map[string]any {
	t.Helper()
	id := fmt.Sprintf("req-%s-%d", cmdType, time.Now().UnixNano())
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
