package interactive

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	sdk "ycode/packages/agent-sdk/src"
	"ycode/packages/coding-agent/src/config"
	core "ycode/packages/coding-agent/src/core"
	"ycode/packages/coding-agent/src/core/tui/theme"
	llm "ycode/packages/llm/src"
	"ycode/packages/tui"
	"ycode/packages/tui/components"
)

const (
	keyUp    = "\x1b[A"
	keyDown  = "\x1b[B"
	keyEnter = "\r"
	keyEsc   = "\x1b"
)

func testPresetSession(t *testing.T, cwd string, p *core.Preset) *core.AgentSession {
	t.Helper()
	sm := core.NewSessionManager(cwd, t.TempDir())
	if p != nil {
		sm.SetPreset(p)
	}
	return &core.AgentSession{SessionManager: sm, Agent: sdk.NewAgent(sdk.AgentOptions{
		InititalState: &sdk.PartialAgentState{Model: &llm.Model[llm.Api]{}},
	})}
}

// newPresetTestOrchestrator: engine + chat + editor container, an isolated
// agent dir, a forge-pinned empty session, and a session-replacement stub
// that mimics runtime.NewSession{Preset} + rebind.
func newPresetTestOrchestrator(t *testing.T) (*Orchestrator, *[]string) {
	t.Helper()
	installAppKeybindings()
	agentDir := t.TempDir()
	t.Setenv(config.EnvAgentDir, agentDir)
	cwd := t.TempDir()
	o := newTestOrchestratorEngine(t)
	o.editorContainer = &tui.Container{}
	o.editorContainer.AddChild(o.editor)
	o.settings = core.InMemorySettingsManager(core.Settings{})
	forge, _ := core.ResolvePreset(core.PresetForge, core.BuiltinPresets())
	o.session = testPresetSession(t, cwd, &forge)
	o.syncPresetSwitch = true
	var switched []string
	o.replacePresetFn = func(p *core.Preset) error {
		switched = append(switched, p.ID)
		o.session = testPresetSession(t, cwd, p)
		return nil
	}
	return o, &switched
}

func chatText(o *Orchestrator) string {
	var b strings.Builder
	for _, c := range o.chat.Children {
		b.WriteString(strings.Join(c.Render(200), "\n"))
		b.WriteString("\n")
	}
	return b.String()
}

func addUserMessage(o *Orchestrator) {
	o.session.SessionManager.AppendMessage(&llm.UserMessage{Role: "user"})
}

func TestPresetLockedAfterFirstMessage(t *testing.T) {
	o, _ := newPresetTestOrchestrator(t)
	if o.presetLocked() {
		t.Fatal("empty session must be unlocked")
	}
	addUserMessage(o)
	if !o.presetLocked() {
		t.Fatal("session with a message must be locked")
	}
}

// /preset bare on an empty session switches (new session pinned to bare),
// keeps the editor draft, and posts a notice with the summary.
func TestPresetCommandSwitchesWhileUnlocked(t *testing.T) {
	o, switched := newPresetTestOrchestrator(t)
	o.editor.SetText("draft prompt")
	o.routeCommand("/preset bare")
	if !reflect.DeepEqual(*switched, []string{"bare"}) {
		t.Fatalf("switched = %v, want [bare]", *switched)
	}
	if got := o.currentPresetID(); got != "bare" {
		t.Errorf("current preset = %q, want bare", got)
	}
	if got := o.editor.GetText(); got != "draft prompt" {
		t.Errorf("editor draft = %q, want kept", got)
	}
	if txt := chatText(o); !strings.Contains(txt, "preset: bare") || !strings.Contains(txt, "bash, read") {
		t.Errorf("missing switch notice:\n%s", txt)
	}
}

func TestPresetCommandLockedShowsNotice(t *testing.T) {
	o, switched := newPresetTestOrchestrator(t)
	addUserMessage(o)
	o.routeCommand("/preset bare")
	o.cyclePreset()
	if len(*switched) != 0 {
		t.Fatalf("locked session switched: %v", *switched)
	}
	if got := o.currentPresetID(); got != "forge" {
		t.Errorf("preset changed to %q while locked", got)
	}
	if txt := chatText(o); strings.Count(txt, "Preset is locked") != 2 {
		t.Errorf("want the locked notice twice (command + alt+p):\n%s", txt)
	}
}

func TestPresetCommandUnknownAndShow(t *testing.T) {
	o, switched := newPresetTestOrchestrator(t)
	o.routeCommand("/preset nope")
	if len(*switched) != 0 {
		t.Fatal("unknown preset must not switch")
	}
	o.routeCommand("/preset")
	txt := chatText(o)
	if !strings.Contains(txt, `Unknown preset "nope"`) || !strings.Contains(txt, "Preset: forge") || !strings.Contains(txt, "unlocked") {
		t.Errorf("unexpected notices:\n%s", txt)
	}
}

// alt+p cycles forge → bare → customs → forge (wrapping).
func TestCyclePresetWraps(t *testing.T) {
	o, switched := newPresetTestOrchestrator(t)
	if err := core.SavePreset(filepath.Join(os.Getenv(config.EnvAgentDir), core.PresetsFile), core.Preset{ID: "logo", Base: "bare"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		o.cyclePreset()
	}
	if !reflect.DeepEqual(*switched, []string{"bare", "workshop", "logo", "forge"}) {
		t.Errorf("cycle order = %v, want [bare workshop logo forge]", *switched)
	}
}

func TestNewCarriesPinnedPreset(t *testing.T) {
	o, _ := newPresetTestOrchestrator(t)
	bare, _ := core.ResolvePreset("bare", core.BuiltinPresets())
	o.session = testPresetSession(t, t.TempDir(), &bare)
	opts := o.newSessionOptions()
	if opts == nil || opts.Preset == nil || opts.Preset.ID != "bare" {
		t.Fatalf("/new options = %+v, want preset bare", opts)
	}
	o.session = testPresetSession(t, t.TempDir(), nil)
	if o.newSessionOptions() != nil {
		t.Error("no pinned preset → nil options")
	}
}

func TestChecklistSemantics(t *testing.T) {
	installAppKeybindings()
	ensureTheme()
	th := theme.GetTheme()
	names := []string{"a", "b", "c"}
	var got *[]string
	done := false
	mk := func(cur, base *[]string) *checklist {
		got, done = nil, false
		return newChecklist("T", names, cur, base, true, th, func(v *[]string) { got, done = v, true }, func() {})
	}

	// nil current → inherit; enter keeps nil.
	cl := mk(nil, &[]string{"a"})
	cl.HandleInput(keyEnter)
	if !done || got != nil {
		t.Fatalf("inherit must yield nil, got %v", got)
	}

	// Toggling a name while inheriting leaves inherit and starts from the base.
	cl = mk(nil, &[]string{"a"})
	cl.HandleInput(keyDown) // a
	cl.HandleInput(keyDown) // b
	cl.HandleInput(" ")
	cl.HandleInput(keyEnter)
	if got == nil || !reflect.DeepEqual(*got, []string{"a", "b"}) {
		t.Fatalf("got %v, want [a b]", got)
	}

	// Unchecking everything yields [] (none), not nil.
	cl = mk(&[]string{"c"}, nil)
	cl.HandleInput(keyUp) // wraps to c
	cl.HandleInput(" ")
	cl.HandleInput(keyEnter)
	if got == nil || *got == nil || len(*got) != 0 {
		t.Fatalf("got %v, want a non-nil empty list", got)
	}

	// Checking the inherit row returns nil again.
	cl = mk(&[]string{"a"}, nil)
	cl.HandleInput(" ")
	cl.HandleInput(keyEnter)
	if got != nil {
		t.Fatalf("inherit row toggled on must yield nil, got %v", *got)
	}

	// Esc cancels without calling done.
	cancelled := false
	cl = newChecklist("T", names, nil, nil, true, th, func(*[]string) { t.Error("done on esc") }, func() { cancelled = true })
	cl.HandleInput(" ")
	cl.HandleInput(keyEsc)
	if !cancelled {
		t.Error("esc must cancel")
	}
}

func TestMergeNamesKeepsDraftNames(t *testing.T) {
	got := mergeNames([]string{"read", "bash"}, &[]string{"gone-ext", "bash"})
	if !reflect.DeepEqual(got, []string{"bash", "gone-ext", "read"}) {
		t.Errorf("mergeNames = %v", got)
	}
}

// typeText feeds characters one at a time (as the terminal does).
func typeText(c tui.InputHandler, s string) {
	for _, r := range s {
		c.HandleInput(string(r))
	}
}

func currentSelector(t *testing.T, o *Orchestrator) tui.InputHandler {
	t.Helper()
	if len(o.editorContainer.Children) != 1 {
		t.Fatalf("editor container has %d children", len(o.editorContainer.Children))
	}
	h, ok := o.editorContainer.Children[0].(tui.InputHandler)
	if !ok {
		t.Fatalf("current selector %T is not an input handler", o.editorContainer.Children[0])
	}
	return h
}

// The editor form: set id, switch skills to none, save to the project scope →
// .ycode/presets.json gets the entry; the manager list comes back.
func TestPresetEditorSavesToProject(t *testing.T) {
	o, _ := newPresetTestOrchestrator(t)
	o.openPresetEditor(presetDraft{p: core.Preset{Base: core.PresetBare}, scope: core.PresetSourceUser})
	form := currentSelector(t, o)

	form.HandleInput(keyEnter) // Id → text input
	typeText(form, "motion")
	form.HandleInput(keyEnter)

	for i := 0; i < 4; i++ { // id → description → base → tools → skills
		form.HandleInput(keyDown)
	}
	form.HandleInput(keyEnter) // skills checklist (inherit from bare = [])
	form.HandleInput(" ")      // inherit row off → explicit (seeded from bare: none)
	form.HandleInput(keyEnter)

	for i := 0; i < 4; i++ { // skills → extensions → prompt mode → prompt text → save to
		form.HandleInput(keyDown)
	}
	form.HandleInput(keyEnter) // user → project
	form.HandleInput(keyDown)  // Save
	form.HandleInput(keyEnter)

	path := core.PresetFilePath(core.PresetSourceProject, "", o.session.SessionManager.GetCwd())
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("project presets.json not written: %v\nchat:\n%s", err, chatText(o))
	}
	var m map[string]map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	e, ok := m["motion"]
	if !ok {
		t.Fatalf("no motion entry: %s", data)
	}
	if e["base"] != "bare" {
		t.Errorf("base = %v", e["base"])
	}
	if sk, ok := e["skills"].([]any); !ok || len(sk) != 0 {
		t.Errorf("skills = %v, want []", e["skills"])
	}
	if _, has := e["tools"]; has {
		t.Errorf("tools untouched must stay inherited (omitted): %v", e["tools"])
	}
	if _, isList := o.editorContainer.Children[0].(*simpleSelector); !isList {
		t.Errorf("after save the manager list should be shown, got %T", o.editorContainer.Children[0])
	}
}

func TestPresetEditorRejectsBuiltinID(t *testing.T) {
	o, _ := newPresetTestOrchestrator(t)
	o.openPresetEditor(presetDraft{p: core.Preset{ID: "forge"}, scope: core.PresetSourceUser})
	form := currentSelector(t, o)
	form.HandleInput(keyUp) // wraps to Save
	form.HandleInput(keyEnter)
	if !strings.Contains(chatText(o), "Preset not saved") {
		t.Errorf("expected a not-saved notice:\n%s", chatText(o))
	}
	if _, err := os.Stat(filepath.Join(os.Getenv(config.EnvAgentDir), core.PresetsFile)); err == nil {
		t.Error("nothing should be written")
	}
}

// Editing a user preset into the project scope moves it (old entry removed).
func TestPresetEditMoveScopeRemovesOld(t *testing.T) {
	o, _ := newPresetTestOrchestrator(t)
	agentDir, cwd := o.presetDirs()
	userPath := core.PresetFilePath(core.PresetSourceUser, agentDir, cwd)
	if err := core.SavePreset(userPath, core.Preset{ID: "keep"}); err != nil {
		t.Fatal(err)
	}
	if err := core.SavePreset(userPath, core.Preset{ID: "mv", Description: "x"}); err != nil {
		t.Fatal(err)
	}
	_, err := o.savePresetDraft(presetDraft{p: core.Preset{ID: "mv", Description: "x"}, origID: "mv",
		origScope: core.PresetSourceUser, scope: core.PresetSourceProject})
	if err != nil {
		t.Fatal(err)
	}
	all, _ := core.LoadPresets(agentDir, cwd)
	if all["mv"].Source != core.PresetSourceProject {
		t.Errorf("mv source = %q, want project", all["mv"].Source)
	}
	data, _ := os.ReadFile(userPath)
	if strings.Contains(string(data), `"mv"`) || !strings.Contains(string(data), `"keep"`) {
		t.Errorf("user file after move:\n%s", data)
	}
}

func TestSettingsSelectorDefaultPreset(t *testing.T) {
	installAppKeybindings()
	ensureTheme()
	var picked string
	cfg := SettingsSelectorConfig{
		DefaultPreset:    "forge",
		AvailablePresets: []components.SelectItem{{Value: "forge", Label: "forge"}, {Value: "bare", Label: "bare"}},
	}
	sel := newSettingsSelector(cfg, SettingsSelectorCallbacks{
		OnDefaultPresetChange: func(id string) { picked = id },
		OnCancel:              func() {},
	}, theme.GetTheme())
	typeText(sel, "Default")  // search filter → the Default preset row
	sel.HandleInput(keyEnter) // open submenu (forge preselected)
	sel.HandleInput(keyDown)  // bare
	sel.HandleInput(keyEnter)
	if picked != "bare" {
		t.Fatalf("default preset callback got %q, want bare", picked)
	}
	if out := strings.Join(sel.Render(120), "\n"); !strings.Contains(out, "bare") {
		t.Errorf("settings list should show the new value:\n%s", out)
	}
}

// The Base row offers every built-in, workshop included.
func TestPresetEditorBaseOffersWorkshop(t *testing.T) {
	o, _ := newPresetTestOrchestrator(t)
	o.openPresetEditor(presetDraft{p: core.Preset{ID: "x", Base: core.PresetBare}, scope: core.PresetSourceUser})
	form := currentSelector(t, o)
	form.HandleInput(keyDown) // description
	form.HandleInput(keyDown) // base
	form.HandleInput(keyEnter)
	if out := strings.Join(form.(tui.Component).Render(120), "\n"); !strings.Contains(out, "workshop") {
		t.Errorf("base after bare should be workshop:\n%s", out)
	}
}
