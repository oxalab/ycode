package main

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	core "ycode/packages/coding-agent/src/core"
	cli "ycode/packages/coding-agent/src/cli"
	llm "ycode/packages/llm/src"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newFactoryRuntime runs the real createRuntimeFactory against an isolated
// agentDir/cwd (no auth, no models) and returns the created session.
func newFactoryRuntime(t *testing.T, parsed cli.Args, agentDir, cwd string, sm *core.SessionManager) *core.AgentSession {
	t.Helper()
	auth := core.NewAuthStorage(filepath.Join(agentDir, "auth.json"))
	factory := createRuntimeFactory(parsed, nil, nil, nil, nil, auth)
	res, err := factory(core.CreateAgentSessionRuntimeFactoryOptions{
		Cwd: cwd, AgentDir: agentDir, SessionManager: sm,
	})
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	return res.Session
}

func sortedTools(s *core.AgentSession) []string {
	names := append([]string{}, s.GetActiveToolNames()...)
	sort.Strings(names)
	return names
}

func TestFactoryBarePresetPinsAndApplies(t *testing.T) {
	agentDir, cwd := t.TempDir(), t.TempDir()
	sm := core.NewSessionManager(cwd, filepath.Join(agentDir, "sessions"))
	s := newFactoryRuntime(t, cli.Args{Preset: core.PresetBare}, agentDir, cwd, sm)

	if got := sortedTools(s); !reflect.DeepEqual(got, []string{"bash", "read"}) {
		t.Errorf("bare tools = %v, want [bash read]", got)
	}
	if !strings.Contains(s.GetSystemPrompt(), "minimal coding assistant") {
		t.Errorf("bare prompt not applied:\n%s", s.GetSystemPrompt())
	}
	if p := sm.GetPreset(); p == nil || p.ID != core.PresetBare {
		t.Errorf("pinned preset = %+v, want bare", p)
	}
}

func TestFactoryForgeMatchesNoPreset(t *testing.T) {
	agentDir, cwd := t.TempDir(), t.TempDir()
	s := newFactoryRuntime(t, cli.Args{}, agentDir, cwd, core.NewInMemorySession(cwd))
	if got := sortedTools(s); !reflect.DeepEqual(got, []string{"bash", "edit", "read", "write"}) {
		t.Errorf("forge tools = %v, want the defaults", got)
	}
	if strings.Contains(s.GetSystemPrompt(), "minimal coding assistant") {
		t.Error("forge must not alter the prompt")
	}
}

func TestFactoryToolsFlagBeatsPreset(t *testing.T) {
	agentDir, cwd := t.TempDir(), t.TempDir()
	s := newFactoryRuntime(t, cli.Args{Preset: core.PresetBare, Tools: []string{"write"}}, agentDir, cwd, core.NewInMemorySession(cwd))
	if got := sortedTools(s); !reflect.DeepEqual(got, []string{"write"}) {
		t.Errorf("tools = %v, want [write] (--tools wins)", got)
	}
}

func TestFactorySettingDefaultPreset(t *testing.T) {
	agentDir, cwd := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(agentDir, "settings.json"), `{"defaultPreset":"bare"}`)
	sm := core.NewInMemorySession(cwd)
	newFactoryRuntime(t, cli.Args{}, agentDir, cwd, sm)
	if p := sm.GetPreset(); p == nil || p.ID != core.PresetBare {
		t.Errorf("preset = %+v, want bare from defaultPreset", p)
	}
}

// A resumed session keeps its pinned copy even after the preset definition is
// edited away, and ignores a different --preset flag.
func TestFactoryResumeUsesPinnedCopy(t *testing.T) {
	agentDir, cwd := t.TempDir(), t.TempDir()
	presetsPath := filepath.Join(agentDir, core.PresetsFile)
	writeFile(t, presetsPath, `{"scribe":{"base":"bare","tools":["read","write"]}}`)

	sessDir := filepath.Join(agentDir, "sessions")
	sm := core.NewSessionManager(cwd, sessDir)
	newFactoryRuntime(t, cli.Args{Preset: "scribe"}, agentDir, cwd, sm)
	sm.AppendMessage(llm.UserMessage{Role: llm.RoleUser})
	sm.AppendMessage(llm.AssistantMessage{Role: llm.RoleAssistant})

	writeFile(t, presetsPath, `{}`) // preset deleted

	resumed := core.OpenSessionManager(sm.GetSessionFile(), sessDir, "")
	s := newFactoryRuntime(t, cli.Args{Preset: core.PresetForge}, agentDir, cwd, resumed)
	if got := sortedTools(s); !reflect.DeepEqual(got, []string{"read", "write"}) {
		t.Errorf("resumed tools = %v, want the pinned [read write]", got)
	}
	if p := resumed.GetPreset(); p == nil || p.ID != "scribe" {
		t.Errorf("resumed preset = %+v, want scribe", p)
	}
}

// A fresh session whose header names a parent inherits the parent's preset
// (the fork-without-leaf / extension newSession(parent) paths).
func TestResolveSessionPresetInheritsParent(t *testing.T) {
	agentDir, cwd := t.TempDir(), t.TempDir()
	sessDir := filepath.Join(agentDir, "sessions")
	parent := core.NewSessionManager(cwd, sessDir)
	bare := core.BuiltinPresets()[core.PresetBare]
	parent.SetPreset(&bare)
	parent.AppendMessage(llm.UserMessage{Role: llm.RoleUser})
	parent.AppendMessage(llm.AssistantMessage{Role: llm.RoleAssistant})

	child := core.NewSessionManager(cwd, sessDir)
	child.NewSessionEntry(parent.GetSessionFile())
	p, _ := resolveSessionPreset(child, "", "", agentDir, cwd)
	if p.ID != core.PresetBare {
		t.Errorf("child preset = %q, want parent's bare", p.ID)
	}
	if got := child.GetPreset(); got == nil || got.ID != core.PresetBare {
		t.Errorf("child not stamped: %+v", got)
	}
}

func TestResolveSessionPresetUnknownWarns(t *testing.T) {
	cwd := t.TempDir()
	p, warns := resolveSessionPreset(core.NewInMemorySession(cwd), "ghost", "", t.TempDir(), cwd)
	if p.ID != core.PresetForge || len(warns) == 0 {
		t.Errorf("unknown preset → %q warns=%v, want forge + warning", p.ID, warns)
	}
}

func TestApplyPresetToLoader(t *testing.T) {
	bare := core.BuiltinPresets()[core.PresetBare]

	lo := &core.DefaultResourceLoaderOptions{}
	applyPresetToLoader(bare, cli.Args{}, lo)
	if !lo.NoSkills || !lo.NoExtensions || lo.SystemPromptOverride == nil {
		t.Errorf("bare → NoSkills=%v NoExtensions=%v override=%v", lo.NoSkills, lo.NoExtensions, lo.SystemPromptOverride != nil)
	}

	lo = &core.DefaultResourceLoaderOptions{}
	applyPresetToLoader(bare, cli.Args{SystemPrompt: "mine"}, lo)
	if lo.SystemPromptOverride != nil {
		t.Error("--system-prompt must beat a replace preset")
	}

	skills := []string{"brand"}
	exts := []string{"x"}
	custom := core.Preset{ID: "c", Skills: &skills, Extensions: &exts,
		Prompt: &core.PresetPrompt{Mode: core.PresetPromptAppend, Text: "extra"}}
	lo = &core.DefaultResourceLoaderOptions{}
	applyPresetToLoader(custom, cli.Args{}, lo)
	if lo.SkillsOverride == nil || lo.ExtensionsOverride == nil {
		t.Error("allowlists should install filters")
	}
	if got := lo.AppendSystemPromptOverride([]string{"file"}); !reflect.DeepEqual(got, []string{"extra", "file"}) {
		t.Errorf("append override = %v, want [extra file]", got)
	}
}

func TestPresetTools(t *testing.T) {
	bare := core.BuiltinPresets()[core.PresetBare]
	if got := presetTools(bare, cli.Args{}); !reflect.DeepEqual(got, []string{"bash", "read"}) {
		t.Errorf("bare → %v", got)
	}
	for _, a := range []cli.Args{{Tools: []string{"x"}}, {NoTools: true}, {NoBuiltinTools: true}} {
		if got := presetTools(bare, a); got != nil {
			t.Errorf("flags %+v → %v, want nil (flags win)", a, got)
		}
	}
	if got := presetTools(core.BuiltinPresets()[core.PresetForge], cli.Args{}); got != nil {
		t.Errorf("forge → %v, want nil", got)
	}
	none := []string{}
	if got := presetTools(core.Preset{Tools: &none}, cli.Args{}); got == nil || len(got) != 0 {
		t.Errorf("[] → %v, want non-nil empty", got)
	}
}

// Workshop keeps the default tools and prompt, appends its guide, and pins no
// machine-specific path in the session header.
func TestFactoryWorkshopPreset(t *testing.T) {
	agentDir, cwd := t.TempDir(), t.TempDir()
	sm := core.NewInMemorySession(cwd)
	s := newFactoryRuntime(t, cli.Args{Preset: core.PresetWorkshop}, agentDir, cwd, sm)
	if got := sortedTools(s); !reflect.DeepEqual(got, []string{"bash", "edit", "read", "write"}) {
		t.Errorf("workshop tools = %v, want the defaults", got)
	}
	guide := filepath.Join(agentDir, "guides", "extensions.md")
	if _, err := os.Stat(guide); err != nil {
		t.Errorf("guide not written: %v", err)
	}
	prompt := s.GetSystemPrompt()
	for _, want := range []string{filepath.ToSlash(guide), "You are in the workshop"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("system prompt lacks %q", want)
		}
	}
	p := sm.GetPreset()
	if p == nil || p.ID != core.PresetWorkshop || p.Prompt == nil {
		t.Fatalf("pinned preset = %+v", p)
	}
	if strings.Contains(p.Prompt.Text, filepath.Base(agentDir)) || strings.Contains(p.Prompt.Text, filepath.ToSlash(agentDir)) {
		t.Errorf("pinned prompt holds a machine path:\n%s", p.Prompt.Text)
	}
}

// Unwritable guides cost a warning and the prompt section, not the session.
func TestFactoryGuidesFailureIsWarning(t *testing.T) {
	agentDir, cwd := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(agentDir, "guides"), "in the way")
	auth := core.NewAuthStorage(filepath.Join(agentDir, "auth.json"))
	res, err := createRuntimeFactory(cli.Args{}, nil, nil, nil, nil, auth)(core.CreateAgentSessionRuntimeFactoryOptions{
		Cwd: cwd, AgentDir: agentDir, SessionManager: core.NewInMemorySession(cwd),
	})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range res.Diagnostics {
		found = found || d.Type == core.DiagnosticWarning && strings.Contains(d.Message, "write guides")
	}
	if !found {
		t.Errorf("diagnostics = %+v, want a guides warning", res.Diagnostics)
	}
	if strings.Contains(res.Session.GetSystemPrompt(), "Ycode documentation") {
		t.Error("prompt names guides that were not written")
	}
}
