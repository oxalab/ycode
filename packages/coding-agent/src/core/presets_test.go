package ycode

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"ycode/packages/coding-agent/src/config"
	"ycode/packages/coding-agent/src/core/extensions"
	llm "ycode/packages/llm/src"
)

func writePresets(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, PresetsFile), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func list(p *[]string) []string {
	if p == nil {
		return nil
	}
	return *p
}

func TestLoadPresetsProjectWinsOverUser(t *testing.T) {
	agentDir, cwd := t.TempDir(), t.TempDir()
	writePresets(t, agentDir, `{"logo":{"description":"user","tools":["read"]},"only-user":{}}`)
	writePresets(t, filepath.Join(cwd, config.ConfigDirName), `{"logo":{"description":"project","tools":["bash"]}}`)

	all, warns := LoadPresets(agentDir, cwd)
	if len(warns) != 0 {
		t.Fatalf("warnings: %v", warns)
	}
	if got := all["logo"].Description; got != "project" {
		t.Errorf("logo description = %q, want project (project file wins)", got)
	}
	if got := list(all["logo"].Tools); !reflect.DeepEqual(got, []string{"bash"}) {
		t.Errorf("logo tools = %v, want [bash]", got)
	}
	if _, ok := all["only-user"]; !ok {
		t.Error("user-only preset missing")
	}
	for _, id := range []string{PresetForge, PresetBare, PresetWorkshop} {
		if _, ok := all[id]; !ok {
			t.Errorf("built-in %q missing", id)
		}
	}
}

func TestResolvePresetBaseInheritance(t *testing.T) {
	agentDir := t.TempDir()
	writePresets(t, agentDir, `{
		"a": {"base":"bare","tools":["read","write"]},
		"b": {"base":"bare","skills":["brand"]},
		"c": {"base":"bare","tools":[]},
		"d": {"tools":["read"]}
	}`)
	all, _ := LoadPresets(agentDir, "")

	a, _ := ResolvePreset("a", all)
	if got := list(a.Tools); !reflect.DeepEqual(got, []string{"read", "write"}) {
		t.Errorf("a tools = %v, want own list", got)
	}
	if a.Skills == nil || len(*a.Skills) != 0 {
		t.Errorf("a skills = %v, want [] inherited from bare", a.Skills)
	}
	if a.Prompt == nil || a.Prompt.Mode != PresetPromptReplace {
		t.Errorf("a prompt = %+v, want bare's replace prompt", a.Prompt)
	}
	if a.Base != "" || a.ID != "a" {
		t.Errorf("resolved copy should be flat with its own id: %+v", a)
	}

	b, _ := ResolvePreset("b", all)
	if got := list(b.Tools); !reflect.DeepEqual(got, []string{"bash", "read"}) {
		t.Errorf("b tools = %v, want bare's [bash read]", got)
	}
	if got := list(b.Skills); !reflect.DeepEqual(got, []string{"brand"}) {
		t.Errorf("b skills = %v, want [brand]", got)
	}

	c, _ := ResolvePreset("c", all)
	if c.Tools == nil || len(*c.Tools) != 0 {
		t.Errorf("c tools = %v, want [] (explicit none, not inherited)", c.Tools)
	}

	d, _ := ResolvePreset("d", all)
	if d.Skills != nil || d.Extensions != nil || d.Prompt != nil {
		t.Errorf("d (base forge) should inherit nil fields: %+v", d)
	}

	// Mutating the resolved copy must not leak into the catalog/built-ins.
	(*a.Skills) = append(*a.Skills, "x")
	if bare := BuiltinPresets()[PresetBare]; len(*bare.Skills) != 0 {
		t.Error("resolved copy aliases the built-in")
	}
}

func TestLoadPresetsWarnings(t *testing.T) {
	agentDir, cwd := t.TempDir(), t.TempDir()
	writePresets(t, agentDir, `{"forge":{"tools":[]},"x":{"base":"nope"},"y":{"prompt":{"mode":"weird","text":"t"}}}`)
	writePresets(t, filepath.Join(cwd, config.ConfigDirName), `{not json`)

	all, warns := LoadPresets(agentDir, cwd)
	joined := strings.Join(warns, "\n")
	for _, want := range []string{"built-in", "unknown base", "append|replace", "invalid JSON"} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings missing %q:\n%s", want, joined)
		}
	}
	if all[PresetForge].Tools != nil {
		t.Error("built-in forge was redefined")
	}
	if all["x"].Base != PresetForge {
		t.Errorf("unknown base → %q, want forge", all["x"].Base)
	}
	if all["y"].Prompt.Mode != PresetPromptAppend {
		t.Errorf("bad prompt mode → %q, want append", all["y"].Prompt.Mode)
	}
}

func TestSelectAndResolveUnknown(t *testing.T) {
	if got := SelectPresetID("bare", "x"); got != "bare" {
		t.Errorf("flag should win, got %q", got)
	}
	if got := SelectPresetID("", "bare"); got != "bare" {
		t.Errorf("setting should be used, got %q", got)
	}
	if got := SelectPresetID("", ""); got != PresetForge {
		t.Errorf("default = %q, want forge", got)
	}
	p, warn := ResolvePreset("ghost", BuiltinPresets())
	if p.ID != PresetForge || warn == "" {
		t.Errorf("unknown → %q warn=%q, want forge with a warning", p.ID, warn)
	}
}

func TestExtensionName(t *testing.T) {
	cases := map[string]string{
		filepath.Join("a", "foo.ts"):           "foo",
		filepath.Join("a", "foo", "index.ts"):  "foo",
		filepath.Join("a", "bar", "index.js"):  "bar",
		filepath.Join("a", "baz.mjs"):          "baz",
	}
	for in, want := range cases {
		if got := ExtensionName(in); got != want {
			t.Errorf("ExtensionName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPresetFiltersKeepAllowedAndCLI(t *testing.T) {
	cliDir := t.TempDir()
	cliSkill := filepath.Join(cliDir, "mine", "SKILL.md")

	sk := PresetSkillsFilter([]string{"brand"}, []string{cliDir})(&LoadSkillsResult{Skills: []Skill{
		{Name: "brand", FilePath: filepath.Join("x", "brand", "SKILL.md")},
		{Name: "other", FilePath: filepath.Join("x", "other", "SKILL.md")},
		{Name: "mine", FilePath: cliSkill},
	}})
	var names []string
	for _, s := range sk.Skills {
		names = append(names, s.Name)
	}
	if !reflect.DeepEqual(names, []string{"brand", "mine"}) {
		t.Errorf("skills kept = %v, want [brand mine]", names)
	}

	cliExt := filepath.Join(cliDir, "cli.ts")
	ex := PresetExtensionsFilter([]string{"keep"}, []string{cliExt})(&extensions.LoadExtensionsResult{Extensions: []*extensions.Extension{
		{Path: filepath.Join("x", "keep.ts")},
		{Path: filepath.Join("x", "drop.ts")},
		{Path: cliExt},
		{Path: "<inline:1>"},
	}})
	var paths []string
	for _, e := range ex.Extensions {
		paths = append(paths, ExtensionName(e.Path))
	}
	if len(paths) != 3 || paths[0] != "keep" || paths[1] != "cli" {
		t.Errorf("extensions kept = %v, want keep, cli, inline", paths)
	}
}

func TestSessionPresetPinRoundTrip(t *testing.T) {
	dir := t.TempDir()
	sm := NewSessionManager(dir, dir)
	bare := BuiltinPresets()[PresetBare]
	sm.SetPreset(&bare) // before flush: in memory only

	sm.AppendMessage(llm.UserMessage{Role: llm.RoleUser})
	sm.AppendMessage(llm.AssistantMessage{Role: llm.RoleAssistant})
	file := sm.GetSessionFile()

	h := ReadSessionHeader(file)
	if h == nil || h.Preset == nil || h.Preset.ID != PresetBare {
		t.Fatalf("flushed header preset = %+v, want bare", h)
	}
	if got := list(h.Preset.Tools); !reflect.DeepEqual(got, []string{"bash", "read"}) {
		t.Errorf("pinned tools = %v", got)
	}

	// After the flush SetPreset must rewrite the header on disk.
	forge := BuiltinPresets()[PresetForge]
	sm.SetPreset(&forge)
	if h := ReadSessionHeader(file); h == nil || h.Preset == nil || h.Preset.ID != PresetForge {
		t.Fatalf("rewritten header preset = %+v, want forge", h)
	}

	reopened := OpenSessionManager(file, dir, "")
	if p := reopened.GetPreset(); p == nil || p.ID != PresetForge {
		t.Errorf("reopened preset = %+v, want forge", p)
	}
	if n := len(reopened.GetEntries()); n != 2 {
		t.Errorf("reopened entries = %d, want 2 (rewrite must keep the body)", n)
	}
}

func TestCreateBranchedSessionCopiesPreset(t *testing.T) {
	dir := t.TempDir()
	sm := NewSessionManager(dir, dir)
	bare := BuiltinPresets()[PresetBare]
	sm.SetPreset(&bare)
	sm.AppendMessage(llm.UserMessage{Role: llm.RoleUser})
	leaf := sm.AppendMessage(llm.AssistantMessage{Role: llm.RoleAssistant})

	src := OpenSessionManager(sm.GetSessionFile(), dir, "")
	newFile := src.CreateBranchedSession(leaf)
	if h := ReadSessionHeader(newFile); h == nil || h.Preset == nil || h.Preset.ID != PresetBare {
		t.Errorf("branched header preset = %+v, want bare", h)
	}

	forked, err := ForkSession(sm.GetSessionFile(), dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	if p := forked.GetPreset(); p == nil || p.ID != PresetBare {
		t.Errorf("ForkSession preset = %+v, want bare", p)
	}
}

func TestGetDefaultPreset(t *testing.T) {
	s := "bare"
	if got := InMemorySettingsManager(Settings{DefaultPreset: &s}).GetDefaultPreset(); got != "bare" {
		t.Errorf("GetDefaultPreset = %q", got)
	}
	if got := InMemorySettingsManager(Settings{}).GetDefaultPreset(); got != "" {
		t.Errorf("unset GetDefaultPreset = %q, want empty", got)
	}
}

func TestWorkshopPreset(t *testing.T) {
	agentDir := t.TempDir()
	writePresets(t, agentDir, `{"tools":{"base":"workshop","tools":["read"]},"workshop":{"tools":[]}}`)
	all, warns := LoadPresets(agentDir, "")
	if len(warns) != 1 || !strings.Contains(warns[0], "workshop") {
		t.Errorf("redefining workshop: warnings = %v, want one about it", warns)
	}

	w, warn := ResolvePreset(PresetWorkshop, all)
	if warn != "" {
		t.Fatal(warn)
	}
	if w.Tools != nil || w.Skills != nil || w.Extensions != nil {
		t.Errorf("workshop must keep forge's full toolbox: %+v", w)
	}
	if w.Prompt == nil || w.Prompt.Mode != PresetPromptAppend || !strings.Contains(w.Prompt.Text, "/reload") {
		t.Errorf("workshop prompt = %+v, want the appended guide", w.Prompt)
	}

	custom, warn := ResolvePreset("tools", all)
	if warn != "" {
		t.Fatal(warn)
	}
	if got := list(custom.Tools); !reflect.DeepEqual(got, []string{"read"}) || custom.Prompt == nil || custom.Prompt.Text != w.Prompt.Text {
		t.Errorf("custom preset on workshop = %+v", custom)
	}
}
