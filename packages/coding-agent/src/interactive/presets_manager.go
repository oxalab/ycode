package interactive

// presets_manager.go: the /presets manager (ycode addition). A list of all
// presets (+ "New preset"), a per-preset action menu (use now / set default /
// copy / edit / delete) and an editor form built on SettingsList. Built-in
// presets are read-only; "Copy as new" on one creates a custom preset whose
// base is that built-in.
//
// Everything here runs under the render lock (selector callbacks), so it uses
// swapInSelector/closeSelector + addNotice directly — no Mutate.

import (
	"fmt"
	"sort"
	"strings"

	"ycode/packages/tui"
	"ycode/packages/tui/components"

	core "ycode/packages/coding-agent/src/core"
	"ycode/packages/coding-agent/src/core/tools"
)

const presetNewValue = "\x00new"

// defaultToolSet is what a preset with no tools list gets (sdk.go defaults).
var defaultToolSet = []string{"read", "bash", "edit", "write"}

// presetDraft is the preset being edited in the form.
type presetDraft struct {
	p         core.Preset // raw (unresolved) preset; Base is forge|bare
	origID    string      // id being edited ("" for a new preset)
	origScope string      // scope origID lives in
	scope     string      // user | project (where Save writes)
}

// showPresetsManager opens the preset list.
func (o *Orchestrator) showPresetsManager() {
	all := o.loadPresetCatalog()
	current := o.currentPresetID()
	def := ""
	if o.settings != nil {
		def = o.settings.GetDefaultPreset()
	}
	items := []components.SelectItem{{Value: presetNewValue, Label: "+ New preset", Description: "Create a custom preset"}}
	for _, id := range core.SortedPresetIDs(all) {
		p := all[id]
		var tags []string
		if p.Source != "" {
			tags = append(tags, p.Source)
		}
		if id == current {
			tags = append(tags, "current")
		}
		if id == def {
			tags = append(tags, "default")
		}
		desc := p.Description
		if len(tags) > 0 {
			desc = strings.TrimSpace(desc + "  [" + strings.Join(tags, ", ") + "]")
		}
		label := id
		if id == current {
			label = "● " + id
		}
		items = append(items, components.SelectItem{Value: id, Label: label, Description: desc})
	}
	list := components.NewSelectList(items, min(len(items), 10), buildSelectListTheme(o.th), settingsSubmenuLayout)
	for i, it := range items {
		if it.Value == current {
			list.SetSelectedIndex(i)
		}
	}
	list.OnSelect = func(item components.SelectItem) {
		if item.Value == presetNewValue {
			o.openPresetEditor(presetDraft{p: core.Preset{Base: core.PresetForge}, scope: core.PresetSourceUser})
			return
		}
		o.openPresetActions(item.Value)
	}
	list.OnCancel = o.closeSelector
	o.swapInSelector(newSimpleSelector(list, o.th))
}

// openPresetActions shows what can be done with preset id.
func (o *Orchestrator) openPresetActions(id string) {
	all := o.loadPresetCatalog()
	p, ok := all[id]
	if !ok {
		o.showPresetsManager()
		return
	}
	resolved, _ := core.ResolvePreset(id, all)
	var items []components.SelectItem
	if id != o.currentPresetID() {
		if o.presetLocked() {
			items = append(items, components.SelectItem{Value: "use", Label: "Use now", Description: "Locked — this session has messages (/new first)"})
		} else {
			items = append(items, components.SelectItem{Value: "use", Label: "Use now", Description: "Switch this (empty) session to " + id})
		}
	}
	items = append(items,
		components.SelectItem{Value: "default", Label: "Set as default", Description: "New sessions start with " + id},
		components.SelectItem{Value: "copy", Label: "Copy as new…", Description: "Create a custom preset from this one"},
	)
	if p.Source != core.PresetSourceBuiltin {
		items = append(items,
			components.SelectItem{Value: "edit", Label: "Edit…", Description: "Change this preset"},
			components.SelectItem{Value: "delete", Label: "Delete", Description: "Remove from " + p.Source + " presets.json"},
		)
	}
	c := &tui.Container{}
	c.AddChild(newDynamicBorder(fgStyle(o.th, "border")))
	c.AddChild(components.NewText(o.th.Bold(o.th.Fg("accent", id))+"  "+o.th.Fg("muted", core.PresetSummary(resolved)), 0, 0, nil))
	list := components.NewSelectList(items, len(items), buildSelectListTheme(o.th), settingsSubmenuLayout)
	list.OnSelect = func(item components.SelectItem) { o.presetAction(id, item.Value) }
	list.OnCancel = o.showPresetsManager
	c.AddChild(list)
	c.AddChild(newDynamicBorder(fgStyle(o.th, "border")))
	o.swapInSelector(&simpleSelector{Container: c, list: list})
}

// presetAction runs one action from the action menu.
func (o *Orchestrator) presetAction(id, action string) {
	all := o.loadPresetCatalog()
	p := all[id]
	agentDir, cwd := o.presetDirs()
	switch action {
	case "use":
		o.closeSelector()
		o.switchPreset(id, o.syncPresetSwitch)
	case "default":
		o.closeSelector()
		if o.settings == nil {
			return
		}
		o.settings.SetDefaultPreset(id)
		o.addNotice(o.th.Fg("dim", "Default preset: "+id+" (applies to new ycode sessions)"))
	case "copy":
		d := presetDraft{scope: core.PresetSourceUser}
		if p.Source == core.PresetSourceBuiltin {
			d.p = core.Preset{Base: id, Description: p.Description}
		} else {
			d.p = copyPreset(p)
			d.p.ID = ""
			if p.Source == core.PresetSourceProject {
				d.scope = core.PresetSourceProject
			}
		}
		o.openPresetEditor(d)
	case "edit":
		o.openPresetEditor(presetDraft{p: copyPreset(p), origID: id, origScope: p.Source, scope: p.Source})
	case "delete":
		o.openPresetDeleteConfirm(id, core.PresetFilePath(p.Source, agentDir, cwd))
	}
}

func (o *Orchestrator) openPresetDeleteConfirm(id, path string) {
	items := []components.SelectItem{
		{Value: "no", Label: "Cancel"},
		{Value: "yes", Label: "Delete " + id, Description: path},
	}
	list := components.NewSelectList(items, len(items), buildSelectListTheme(o.th), settingsSubmenuLayout)
	list.OnSelect = func(item components.SelectItem) {
		if item.Value != "yes" {
			o.openPresetActions(id)
			return
		}
		if err := core.DeletePreset(path, id); err != nil {
			o.addNotice(o.th.Fg("error", "Could not delete preset: "+err.Error()))
		} else {
			o.addNotice(o.th.Fg("dim", "Deleted preset "+id))
		}
		o.showPresetsManager()
	}
	list.OnCancel = func() { o.openPresetActions(id) }
	o.swapInSelector(newSimpleSelector(list, o.th))
}

// copyPreset deep-copies p (pointer slices / prompt are not shared).
func copyPreset(p core.Preset) core.Preset {
	cp := func(s *[]string) *[]string {
		if s == nil {
			return nil
		}
		out := append([]string{}, (*s)...)
		return &out
	}
	out := p
	out.Tools, out.Skills, out.Extensions, out.MCP = cp(p.Tools), cp(p.Skills), cp(p.Extensions), cp(p.MCP)
	if p.Prompt != nil {
		pp := *p.Prompt
		out.Prompt = &pp
	}
	return out
}

// listSummary is how a pointer list shows in the form.
func listSummary(v *[]string) string {
	switch {
	case v == nil:
		return "inherit"
	case len(*v) == 0:
		return "none"
	}
	return strings.Join(*v, ", ")
}

// mergeNames returns the sorted union of a and the names in draft (so a name
// the draft uses but that is not installed is still shown, never dropped).
func mergeNames(a []string, draft *[]string) []string {
	set := map[string]bool{}
	for _, n := range a {
		set[n] = true
	}
	if draft != nil {
		for _, n := range *draft {
			set[n] = true
		}
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// presetToolCandidates: built-in tool names + tools registered in the session.
func (o *Orchestrator) presetToolCandidates() []string {
	var names []string
	for n := range tools.AllToolNames {
		names = append(names, string(n))
	}
	if o.session != nil {
		for _, e := range o.session.GetAllTools() {
			names = append(names, e.Definition.Name)
		}
	}
	return mergeNames(names, nil)
}

// validatePresetID checks a new/renamed id.
func validatePresetID(id string) error {
	if id == "" {
		return fmt.Errorf("id is required")
	}
	if strings.ContainsAny(id, " \t/\\") {
		return fmt.Errorf("id %q must not contain spaces or slashes", id)
	}
	if _, ok := core.BuiltinPresets()[id]; ok {
		return fmt.Errorf("%q is a built-in preset", id)
	}
	return nil
}

// savePresetDraft validates and writes the draft; on rename it removes the old
// entry. Returns the path written.
func (o *Orchestrator) savePresetDraft(d presetDraft) (string, error) {
	if err := validatePresetID(d.p.ID); err != nil {
		return "", err
	}
	agentDir, cwd := o.presetDirs()
	path := core.PresetFilePath(d.scope, agentDir, cwd)
	p := copyPreset(d.p)
	if err := core.SavePreset(path, p); err != nil {
		return "", err
	}
	if d.origID != "" && (d.origID != p.ID || d.origScope != d.scope) {
		// Renamed or moved: drop the old entry from the scope it came from.
		_ = core.DeletePreset(core.PresetFilePath(d.origScope, agentDir, cwd), d.origID)
	}
	return path, nil
}

// openPresetEditor shows the editor form for d.
func (o *Orchestrator) openPresetEditor(d presetDraft) {
	if d.p.Base == "" {
		d.p.Base = core.PresetForge
	}
	draft := &d
	skillNames, extNames := []string{}, []string{}
	agentDir, cwd := o.presetDirs()
	if o.settings != nil {
		skillNames, extNames = core.ListPresetCandidates(cwd, agentDir, o.settings)
	}
	toolNames := o.presetToolCandidates()

	var list *components.SettingsList
	base := func() core.Preset { return core.BuiltinPresets()[draft.p.Base] }
	promptMode := func() string {
		if draft.p.Prompt == nil || draft.p.Prompt.Mode == "" {
			return "inherit"
		}
		return draft.p.Prompt.Mode
	}
	promptText := func() string {
		if draft.p.Prompt == nil || draft.p.Prompt.Text == "" {
			return "(empty)"
		}
		t := strings.ReplaceAll(draft.p.Prompt.Text, "\n", " ")
		if len(t) > 40 {
			t = t[:40] + "…"
		}
		return t
	}
	orEmpty := func(s, empty string) string {
		if s == "" {
			return empty
		}
		return s
	}
	textInput := func(title, value string, apply func(string), done func(string)) tui.Component {
		in := NewExtensionInput(nil, title, "", 0, o.th,
			func(v string) { apply(strings.TrimSpace(v)); done("·") },
			func() { done("") })
		in.input.SetValue(value)
		in.SetFocused(true)
		return in
	}
	checklistSub := func(id, title string, names []string, get func() *[]string, set func(*[]string), baseVal *[]string) func(string, func(string)) tui.Component {
		return func(_ string, done func(string)) tui.Component {
			return newChecklist(title, mergeNames(names, get()), get(), baseVal, true, o.th,
				func(v *[]string) { set(v); done("·") },
				func() { done("") })
		}
	}
	// After any submenu closes, re-derive every displayed value from the draft
	// (done("·") only signals "changed"; the real value lives in the draft).
	refresh := func() {
		if list == nil {
			return
		}
		list.UpdateValue("id", orEmpty(draft.p.ID, "(required)"))
		list.UpdateValue("description", orEmpty(draft.p.Description, "(none)"))
		list.UpdateValue("tools", listSummary(draft.p.Tools))
		list.UpdateValue("skills", listSummary(draft.p.Skills))
		list.UpdateValue("extensions", listSummary(draft.p.Extensions))
		list.UpdateValue("prompt-text", promptText())
	}

	items := []components.SettingItem{
		{ID: "id", Label: "Id", Description: "Name used by --preset, /preset and presets.json",
			CurrentValue: orEmpty(draft.p.ID, "(required)"),
			Submenu: func(_ string, done func(string)) tui.Component {
				return textInput("Preset id", draft.p.ID, func(v string) { draft.p.ID = v }, done)
			}},
		{ID: "description", Label: "Description", CurrentValue: orEmpty(draft.p.Description, "(none)"),
			Submenu: func(_ string, done func(string)) tui.Component {
				return textInput("Description", draft.p.Description, func(v string) { draft.p.Description = v }, done)
			}},
		{ID: "base", Label: "Base", Description: "Built-in preset that 'inherit' fields come from",
			CurrentValue: draft.p.Base, Values: []string{core.PresetForge, core.PresetBare}},
		{ID: "tools", Label: "Tools", Description: "Active tools (inherit = base's tools)",
			CurrentValue: listSummary(draft.p.Tools),
			Submenu: func(cur string, done func(string)) tui.Component {
				bv := base().Tools
				if bv == nil {
					bv = &defaultToolSet
				}
				return checklistSub("tools", "Tools", toolNames,
					func() *[]string { return draft.p.Tools }, func(v *[]string) { draft.p.Tools = v }, bv)(cur, done)
			}},
		{ID: "skills", Label: "Skills", Description: "Skills loaded (inherit = base's skills)",
			CurrentValue: listSummary(draft.p.Skills),
			Submenu: func(cur string, done func(string)) tui.Component {
				return checklistSub("skills", "Skills", skillNames,
					func() *[]string { return draft.p.Skills }, func(v *[]string) { draft.p.Skills = v }, base().Skills)(cur, done)
			}},
		{ID: "extensions", Label: "Extensions", Description: "Extensions loaded (inherit = base's extensions)",
			CurrentValue: listSummary(draft.p.Extensions),
			Submenu: func(cur string, done func(string)) tui.Component {
				return checklistSub("extensions", "Extensions", extNames,
					func() *[]string { return draft.p.Extensions }, func(v *[]string) { draft.p.Extensions = v }, base().Extensions)(cur, done)
			}},
		{ID: "prompt-mode", Label: "Prompt mode", Description: "append adds the text to the system prompt; replace swaps it",
			CurrentValue: promptMode(), Values: []string{"inherit", core.PresetPromptAppend, core.PresetPromptReplace}},
		{ID: "prompt-text", Label: "Prompt text", CurrentValue: promptText(),
			Submenu: func(_ string, done func(string)) tui.Component {
				cur := ""
				if draft.p.Prompt != nil {
					cur = draft.p.Prompt.Text
				}
				ed := NewExtensionEditor(o.engine, o.kb, "Prompt text", cur, o.th,
					func(v string) {
						if draft.p.Prompt == nil {
							draft.p.Prompt = &core.PresetPrompt{Mode: core.PresetPromptAppend}
						}
						draft.p.Prompt.Text = v
						done("·")
					},
					func() { done("") })
				ed.SetFocused(true)
				return ed
			}},
		{ID: "scope", Label: "Save to", Description: "user: ~/.ycode/agent/presets.json · project: .ycode/presets.json",
			CurrentValue: draft.scope, Values: []string{core.PresetSourceUser, core.PresetSourceProject}},
		{ID: "save", Label: "Save", Description: "Write the preset and return to the list", CurrentValue: "↵",
			Submenu: func(_ string, done func(string)) tui.Component {
				path, err := o.savePresetDraft(*draft)
				if err != nil {
					o.addNotice(o.th.Fg("error", "Preset not saved: "+err.Error()))
					return nil
				}
				o.addNotice(o.th.Fg("dim", "Saved preset "+draft.p.ID+" → "+path))
				o.showPresetsManager()
				return nil
			}},
	}

	list = components.NewSettingsList(items, 12, buildSettingsListTheme(o.th),
		func(id, v string) {
			switch id {
			case "base":
				draft.p.Base = v
			case "scope":
				draft.scope = v
			case "prompt-mode":
				if v == "inherit" {
					draft.p.Prompt = nil
				} else {
					if draft.p.Prompt == nil {
						draft.p.Prompt = &core.PresetPrompt{}
					}
					draft.p.Prompt.Mode = v
				}
			}
			refresh()
		},
		o.showPresetsManager,
	)

	title := "New preset"
	if d.origID != "" {
		title = "Edit preset " + d.origID
	}
	c := &tui.Container{}
	c.AddChild(newDynamicBorder(fgStyle(o.th, "border")))
	c.AddChild(components.NewText(o.th.Bold(o.th.Fg("accent", title)), 0, 0, nil))
	c.AddChild(components.NewSpacer(1))
	c.AddChild(list)
	c.AddChild(newDynamicBorder(fgStyle(o.th, "border")))
	o.swapInSelector(&settingsSelector{Container: c, list: list})
}
