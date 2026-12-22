package ycode

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	sdk "ycode/packages/agent-sdk/src"
	"ycode/packages/coding-agent/src/config"
	llm "ycode/packages/llm/src"
)

func readJSONMap(t *testing.T, path string) map[string]map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	m := map[string]map[string]any{}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("parse %s: %v\n%s", path, err, data)
	}
	return m
}

// SavePreset keeps other entries, omits id/source, and refuses built-ins;
// DeletePreset removes only the given id.
func TestSaveDeletePresetRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", PresetsFile) // dir is created on save
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"keep":{"description":"untouched","tools":["read"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	none := []string{}
	p := Preset{ID: "logo", Source: PresetSourceUser, Description: "Logo work", Base: PresetBare,
		Skills: &none, Prompt: &PresetPrompt{Mode: PresetPromptAppend, Text: "Think in shapes."}}
	if err := SavePreset(path, p); err != nil {
		t.Fatalf("SavePreset: %v", err)
	}
	m := readJSONMap(t, path)
	if m["keep"]["description"] != "untouched" {
		t.Errorf("other entry lost: %v", m)
	}
	logo := m["logo"]
	if _, has := logo["id"]; has {
		t.Errorf("id must not be repeated inside the entry: %v", logo)
	}
	if _, has := logo["Source"]; has {
		t.Errorf("source must not be persisted: %v", logo)
	}
	if sk, ok := logo["skills"].([]any); !ok || len(sk) != 0 {
		t.Errorf("explicit [] skills must persist as [], got %v", logo["skills"])
	}
	if _, has := logo["tools"]; has {
		t.Errorf("nil tools must be omitted (inherit), got %v", logo["tools"])
	}

	// Loaded back through LoadPresets it is equal (modulo Source).
	all, warns := LoadPresets(dir+"/sub", t.TempDir())
	if len(warns) != 0 {
		t.Fatalf("warnings: %v", warns)
	}
	got := all["logo"]
	if got.Source != PresetSourceUser || got.ID != "logo" || got.Base != PresetBare ||
		got.Prompt == nil || got.Prompt.Text != "Think in shapes." || got.Skills == nil || len(*got.Skills) != 0 {
		t.Errorf("round trip mismatch: %+v", got)
	}

	if err := SavePreset(path, Preset{ID: PresetForge}); err == nil {
		t.Error("saving a built-in id must fail")
	}
	if err := SavePreset(path, Preset{}); err == nil {
		t.Error("saving without an id must fail")
	}
	if err := DeletePreset(path, PresetBare); err == nil {
		t.Error("deleting a built-in must fail")
	}
	if err := DeletePreset(path, "logo"); err != nil {
		t.Fatalf("DeletePreset: %v", err)
	}
	m = readJSONMap(t, path)
	if _, has := m["logo"]; has {
		t.Error("logo still present after delete")
	}
	if _, has := m["keep"]; !has {
		t.Error("delete removed an unrelated entry")
	}
	if err := DeletePreset(filepath.Join(dir, "missing.json"), "x"); err != nil {
		t.Errorf("deleting from a missing file must be a no-op: %v", err)
	}
}

func TestPresetFilePathAndSources(t *testing.T) {
	agentDir, cwd := t.TempDir(), t.TempDir()
	if got := PresetFilePath(PresetSourceUser, agentDir, cwd); got != filepath.Join(agentDir, PresetsFile) {
		t.Errorf("user path = %s", got)
	}
	proj := PresetFilePath(PresetSourceProject, agentDir, cwd)
	if proj != filepath.Join(cwd, config.ConfigDirName, PresetsFile) {
		t.Errorf("project path = %s", proj)
	}
	if err := SavePreset(proj, Preset{ID: "p1"}); err != nil {
		t.Fatal(err)
	}
	if err := SavePreset(PresetFilePath(PresetSourceUser, agentDir, cwd), Preset{ID: "u1"}); err != nil {
		t.Fatal(err)
	}
	all, _ := LoadPresets(agentDir, cwd)
	for id, want := range map[string]string{"forge": PresetSourceBuiltin, "bare": PresetSourceBuiltin, "p1": PresetSourceProject, "u1": PresetSourceUser} {
		if all[id].Source != want {
			t.Errorf("%s source = %q, want %q", id, all[id].Source, want)
		}
	}
	if got := SortedPresetIDs(all); !reflect.DeepEqual(got, []string{"forge", "bare", "workshop", "p1", "u1"}) {
		t.Errorf("SortedPresetIDs = %v", got)
	}
}

func TestPresetSummary(t *testing.T) {
	bare, _ := ResolvePreset(PresetBare, BuiltinPresets())
	if got := PresetSummary(bare); got != "bash, read · no skills · no extensions · prompt replace" {
		t.Errorf("bare summary = %q", got)
	}
	if got := PresetSummary(BuiltinPresets()[PresetForge]); got != "default tools · all skills · all extensions" {
		t.Errorf("forge summary = %q", got)
	}
}

// ListPresetCandidates finds local skills and extensions without loading or
// installing anything; a missing npm package is skipped.
func TestListPresetCandidates(t *testing.T) {
	agentDir, cwd := t.TempDir(), t.TempDir()
	home := t.TempDir() // isolate from the real ~/.agents / ~/.claude skill dirs
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("npm_config_registry", "http://127.0.0.1:1") // never reach a registry
	skillDir := filepath.Join(agentDir, "skills", "motion")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
		[]byte("---\nname: motion\ndescription: Motion design helper\n---\nBody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	extDir := filepath.Join(agentDir, "extensions")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "plan-mode.ts"), []byte("export default function(){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sm := InMemorySettingsManager(Settings{Packages: []PackageSource{"npm:@nobody/not-installed-pkg"}})

	skills, exts := ListPresetCandidates(cwd, agentDir, sm)
	// Ancestor .agents/skills dirs of the temp cwd may add more; only require
	// ours (and sorted output).
	found := false
	for _, s := range skills {
		found = found || s == "motion"
	}
	if !found || !sort.StringsAreSorted(skills) {
		t.Errorf("skills = %v, want sorted and containing motion", skills)
	}
	if !reflect.DeepEqual(exts, []string{"plan-mode"}) {
		t.Errorf("extensions = %v, want [plan-mode]", exts)
	}
	if _, err := os.Stat(filepath.Join(agentDir, "npm")); err == nil {
		t.Error("a missing package must not be installed")
	}
}

func TestSetDefaultPresetPersists(t *testing.T) {
	agentDir, cwd := t.TempDir(), t.TempDir()
	sm := NewSettingsManagerFromDirs(cwd, agentDir)
	sm.SetDefaultPreset("bare")
	sm.Flush()
	if got := sm.GetDefaultPreset(); got != "bare" {
		t.Errorf("GetDefaultPreset = %q", got)
	}
	if got := NewSettingsManagerFromDirs(cwd, agentDir).GetDefaultPreset(); got != "bare" {
		t.Errorf("not persisted: reloaded GetDefaultPreset = %q", got)
	}
	data, _ := os.ReadFile(filepath.Join(agentDir, "settings.json"))
	if !strings.Contains(string(data), `"defaultPreset": "bare"`) {
		t.Errorf("settings.json missing defaultPreset:\n%s", data)
	}
}

// NewSession{Preset} pins the preset on the new SessionManager before the
// factory runs (so the factory applies it like a startup preset).
func TestNewSessionPinsPreset(t *testing.T) {
	dir := t.TempDir()
	old := &AgentSession{SessionManager: NewSessionManager(dir, dir), Agent: sdk.NewAgent(sdk.AgentOptions{
		InititalState: &sdk.PartialAgentState{Model: &llm.Model[llm.Api]{}},
	}), agentEventQueue: make(chan func())}
	var seen *Preset
	stop := errors.New("stop after capture")
	r := &AgentSessionRuntime{
		session:  old,
		services: &AgentSessionServices{AgentDir: dir},
		createRuntime: func(o CreateAgentSessionRuntimeFactoryOptions) (*CreateAgentSessionRuntimeResult, error) {
			seen = o.SessionManager.GetPreset()
			return nil, stop
		},
	}
	bare, _ := ResolvePreset(PresetBare, BuiltinPresets())
	if _, err := r.NewSession(&NewSessionRuntimeOptions{Preset: &bare}); !errors.Is(err, stop) {
		t.Fatalf("NewSession err = %v", err)
	}
	if seen == nil || seen.ID != PresetBare {
		t.Fatalf("factory saw preset %+v, want bare", seen)
	}
}
