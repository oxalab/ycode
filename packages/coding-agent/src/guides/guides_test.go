package guides_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"ycode/packages/coding-agent/src/core/extensions"
	"ycode/packages/coding-agent/src/guides"
)

func ensure(t *testing.T) string {
	t.Helper()
	dir, err := guides.Ensure(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestEnsureWritesRepairsAndLeavesUnchanged(t *testing.T) {
	agentDir := filepath.Join(t.TempDir(), "agent") // created on demand
	dir, err := guides.Ensure(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	ext, pre := filepath.Join(dir, guides.ExtensionsDoc), filepath.Join(dir, guides.PresetsDoc)
	want := read(t, ext)
	if want == "" || read(t, pre) == "" {
		t.Fatal("guides are empty")
	}
	if ex, _ := filepath.Glob(filepath.Join(dir, guides.ExamplesDir, "*.ts")); len(ex) != 4 {
		t.Fatalf("examples = %v, want 4", ex)
	}

	if err := os.WriteFile(ext, []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(pre, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := guides.Ensure(agentDir); err != nil {
		t.Fatal(err)
	}
	if read(t, ext) != want {
		t.Error("an edited guide must be restored")
	}
	if st, _ := os.Stat(pre); !st.ModTime().Equal(old) {
		t.Error("an unchanged guide must not be rewritten")
	}
}

func TestEnsureReportsFailure(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if dir, err := guides.Ensure(file); err == nil || dir != "" {
		t.Errorf("Ensure under a file = %q, %v; want an error and no directory", dir, err)
	}
}

// load runs extension files through the real loader with a stub UI. select
// answers with pick; notify messages are collected.
func load(t *testing.T, pick int, paths ...string) (*extensions.LoadExtensionsResult, map[string]any, func() []string) {
	t.Helper()
	cwd := t.TempDir()
	res := extensions.LoadExtensions(paths, cwd, nil)
	if len(res.Errors) != 0 {
		t.Fatalf("load errors: %+v", res.Errors)
	}
	var mu sync.Mutex
	var notes []string
	ctx := map[string]any{"cwd": cwd, "hasUI": true, "ui": &extensions.ExtensionUIContext{
		Select:  func(string, []string, int, int) (int, error) { return pick, nil },
		Confirm: func(string, string, int) (bool, error) { return true, nil },
		Input:   func(string, string, int) (string, error) { return "", nil },
		Editor:  func(string, string) (string, error) { return "", nil },
		Status:  func(string, string) {},
		Notify: func(m, _ string) {
			mu.Lock()
			defer mu.Unlock()
			notes = append(notes, m)
		},
	}}
	jr := res.JSRuntime.(*extensions.JSRuntime)
	jr.SetToolCtxProvider(func() map[string]any { return ctx })
	jr.SetCommandCtxProvider(func() map[string]any { return ctx })
	return res, ctx, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), notes...)
	}
}

func resultText(t *testing.T, result any) string {
	t.Helper()
	m, _ := result.(map[string]any)
	c, _ := m["content"].([]any)
	if len(c) == 0 {
		t.Fatalf("tool returned no content: %#v", result)
	}
	s, _ := c[0].(map[string]any)["text"].(string)
	return s
}

func TestExampleHelloTool(t *testing.T) {
	res, _, _ := load(t, 0, filepath.Join(ensure(t), "examples", "hello-tool.ts"))
	out, err := res.Extensions[0].Tools["hello"].Definition.Execute(context.Background(), []byte(`{"name":"Ada"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := resultText(t, out); got != "Hello, Ada!" {
		t.Errorf("hello = %q", got)
	}
}

func TestExampleGitStatusTool(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", os.TempDir())
	res, ctx, _ := load(t, 0, filepath.Join(ensure(t), "examples", "git-status-tool.ts"))
	run := res.Extensions[0].Tools["git_status"].Definition.Execute

	// Outside a repository git fails and the thrown error reaches the caller.
	if _, err := run(context.Background(), []byte(`{}`)); err == nil || !strings.Contains(err.Error(), "git status failed") {
		t.Errorf("err = %v, want the example's error", err)
	}

	cwd := ctx["cwd"].(string)
	if out, err := exec.Command("git", "init", cwd).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(cwd, "new.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := run(context.Background(), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := resultText(t, out); !strings.Contains(got, "?? new.txt") {
		t.Errorf("git_status = %q", got)
	}
}

func TestExampleCommandWithDialog(t *testing.T) {
	for pick, want := range map[int]string{1: "You picked blue", -1: "Cancelled"} {
		res, _, notes := load(t, pick, filepath.Join(ensure(t), "examples", "command-with-dialog.ts"))
		if err := res.Extensions[0].Commands["pick-color"].Handler("red blue", context.Background()); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(5 * time.Second); len(notes()) == 0 && time.Now().Before(end); {
			time.Sleep(10 * time.Millisecond)
		}
		if got := notes(); len(got) != 1 || got[0] != want {
			t.Errorf("select=%d: notices = %v, want %q", pick, got, want)
		}
	}
}

func TestExamplePermissionGate(t *testing.T) {
	res, ctx, _ := load(t, 0, filepath.Join(ensure(t), "examples", "permission-gate.ts"))
	handler := res.Extensions[0].Handlers["tool_call"][0]
	allow, asked := false, 0
	ctx["ui"].(*extensions.ExtensionUIContext).Confirm = func(string, string, int) (bool, error) {
		asked++
		return allow, nil
	}
	for command, dangerous := range map[string]bool{
		"rm -rf build": true, "git push origin main --force": true, "ls -la": false, "git push": false,
	} {
		for _, allow = range []bool{false, true} {
			asked = 0
			out, err := handler(map[string]any{"type": "tool_call", "toolName": "bash", "input": map[string]any{"command": command}}, ctx)
			if err != nil {
				t.Fatal(err)
			}
			m, _ := out.(map[string]any)
			if got, want := m["block"] == true, dangerous && !allow; got != want {
				t.Errorf("%q, allow=%v: blocked = %v, want %v (%#v)", command, allow, got, want, out)
			}
			if (asked == 1) != dangerous {
				t.Errorf("%q: asked %d times", command, asked)
			}
		}
	}
}

// documented returns the methods named in the first column of the guide's
// tables, e.g. every X in "| `pi.X(...)` | ...".
func documented(doc, object string) []string {
	var names []string
	for _, m := range regexp.MustCompile("(?m)^\\| `"+regexp.QuoteMeta(object)+"\\.(\\w+)[`(]").FindAllStringSubmatch(doc, -1) {
		names = append(names, m[1])
	}
	sort.Strings(names)
	return names
}

// The guide must name exactly the methods the live host has: a missing one is
// undocumented, an extra one sends the model after something that isn't there.
func TestExtensionGuideMatchesHost(t *testing.T) {
	doc := read(t, filepath.Join(ensure(t), guides.ExtensionsDoc))
	probe := filepath.Join(t.TempDir(), "probe.ts")
	if err := os.WriteFile(probe, []byte(`export default function (pi) {
  const methods = (o) => Object.keys(o).filter((k) => typeof o[k] === "function").sort().join(" ");
  const api = methods(pi);
  pi.registerTool({ name: "probe", description: "p", parameters: { type: "object" },
    execute(id, params, signal, onUpdate, ctx) {
      return { content: [{ type: "text", text: api + "|" + methods(ctx.ui) }] };
    } });
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	res, _, _ := load(t, 0, probe)
	out, err := res.Extensions[0].Tools["probe"].Definition.Execute(context.Background(), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	api, ui, _ := strings.Cut(resultText(t, out), "|")
	if got := strings.Join(documented(doc, "pi"), " "); got != api || api == "" {
		t.Errorf("pi methods\n guide: %s\n  host: %s", got, api)
	}
	if got := strings.Join(documented(doc, "ctx.ui"), " "); got != ui || ui == "" {
		t.Errorf("ctx.ui methods\n guide: %s\n  host: %s", got, ui)
	}
}
