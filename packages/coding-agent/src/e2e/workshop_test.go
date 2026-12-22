package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The workshop flow in the real binary: the guides are on disk and named in
// the prompt, and the shipped examples work as project extensions (a tool, a
// gate that blocks a call, pi.sendMessage reaching the next request).
func TestWorkshopPresetWithExampleExtensions(t *testing.T) {
	sb := newSandbox(t)
	extDir := filepath.Join(sb.projectDir, ".ycode", "extensions")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	examples := filepath.Join("..", "guides", "examples")
	for _, name := range []string{"hello-tool.ts", "permission-gate.ts"} {
		b, err := os.ReadFile(filepath.Join(examples, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(extDir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mark := filepath.Join(t.TempDir(), "mark.ts")
	if err := os.WriteFile(mark, []byte(`export default function (pi) {
  pi.registerCommand("mark", { description: "m", handler: (args, ctx) => { pi.sendMessage("CTX-MARK"); ctx.ui.notify("MARKED"); } });
}`), 0o644); err != nil {
		t.Fatal(err)
	}

	victim := filepath.Join(sb.projectDir, "victim")
	if err := os.MkdirAll(victim, 0o755); err != nil {
		t.Fatal(err)
	}
	srv := newLLMServer(t,
		func(body map[string]any) []string {
			if !contains(toolNames(body), "hello") {
				t.Errorf("tools = %v, want hello", toolNames(body))
			}
			dump := fmt.Sprint(body["messages"])
			for _, want := range []string{slash(sb.agentDir) + "/guides/extensions.md", "You are in the workshop", "CTX-MARK"} {
				if !strings.Contains(dump, want) {
					t.Errorf("request 1 lacks %q", want)
				}
			}
			return toolCallChunks("call_1", "hello", `{"name":"Ada"}`)
		},
		func(body map[string]any) []string {
			if trs := toolResultMessages(body); len(trs) != 1 || !strings.Contains(toolResultText(trs[0]), "Hello, Ada!") {
				t.Errorf("hello result = %v", trs)
			}
			return toolCallChunks("call_2", "bash", `{"command":"rm -rf victim"}`)
		},
		func(body map[string]any) []string {
			if trs := toolResultMessages(body); len(trs) != 2 || !strings.Contains(toolResultText(trs[1]), "Blocked by permission-gate") {
				t.Errorf("gate result = %v", trs)
			}
			return textChunks("done")
		})
	writeModelsConfig(t, sb, srv.url())

	p := startRPC(t, sb, mark, "--preset", "workshop")
	mustSuccess(t, p.request(t, "prompt", map[string]any{"message": "/mark"}, rpcWait), "/mark")
	if p.waitNotify("MARKED", rpcWait) == nil {
		t.Fatalf("/mark did not run; stderr:\n%s", p.stderr.String())
	}
	p.send(map[string]any{"id": "p1", "type": "prompt", "message": "go"})
	ask := p.waitUIRequest("confirm", rpcWait)
	if ask == nil {
		t.Fatalf("the gate did not ask; stderr:\n%s", p.stderr.String())
	}
	p.respondUI(ask["id"].(string), map[string]any{"confirmed": false})
	p.waitAgentEndN(t, 1, 60*time.Second)

	if n := len(srv.bodies()); n != 3 {
		t.Errorf("provider requests = %d, want 3", n)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Errorf("the blocked command ran: %v", err)
	}
	if errs := p.extensionErrors(); len(errs) > 0 {
		t.Errorf("extension errors: %v", errs)
	}
	p.closeStdin()
	if err := p.waitExit(15 * time.Second); err != nil {
		t.Fatalf("exit: %v; stderr:\n%s", err, p.stderr.String())
	}
}
