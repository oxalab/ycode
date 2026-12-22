package interactive

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ycode/packages/coding-agent/src/config"
	core "ycode/packages/coding-agent/src/core"
)

// /reload names each extension that failed to load, still loads the good ones,
// and goes back to the plain message once the file is fixed.
func TestReloadReportsBrokenExtensions(t *testing.T) {
	agentDir, cwd := t.TempDir(), t.TempDir()
	t.Setenv(config.EnvAgentDir, agentDir)
	services, err := core.CreateAgentSessionServices(core.CreateAgentSessionServicesOptions{Cwd: cwd, AgentDir: agentDir})
	if err != nil {
		t.Fatal(err)
	}
	created, err := core.CreateAgentSessionFromServices(core.CreateAgentSessionFromServicesOptions{
		Services: services, SessionManager: core.NewInMemorySession(cwd),
	})
	if err != nil {
		t.Fatal(err)
	}
	o := newTestOrchestratorEngine(t)
	o.session, o.settings = created.Session, services.SettingsManager

	write := func(name, body string) {
		path := filepath.Join(cwd, config.ConfigDirName, "extensions", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reload := func(done string) string {
		o.engine.Mutate(func() { o.chat.Clear(); o.cmdReload() })
		var text string
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			o.engine.Mutate(func() { text = chatText(o) })
			if strings.Contains(text, done) {
				return text
			}
		}
		t.Fatalf("reload never printed %q:\n%s", done, text)
		return ""
	}

	write("broken.ts", `export default function (pi) { throw new Error("kaboom"); }`)
	write("good.ts", `export default function (pi) { pi.registerTool({ name: "good_tool", description: "d",
		parameters: { type: "object" }, execute() { return { content: [] }; } }); }`)
	text := reload("Reloaded, except")
	if !strings.Contains(text, "broken.ts") || !strings.Contains(text, "kaboom") {
		t.Errorf("error should name the file and the reason:\n%s", text)
	}
	if strings.Contains(text, "good.ts") || strings.Contains(text, "Resources reloaded") {
		t.Errorf("unexpected notice:\n%s", text)
	}
	found := false
	for _, name := range o.session.GetActiveToolNames() {
		found = found || name == "good_tool"
	}
	if !found {
		t.Errorf("good_tool not active after reload: %v", o.session.GetActiveToolNames())
	}

	write("broken.ts", `export default function (pi) {}`)
	if text := reload("Resources reloaded"); strings.Contains(text, "Failed to load") {
		t.Errorf("fixed extension still reported:\n%s", text)
	}
}
