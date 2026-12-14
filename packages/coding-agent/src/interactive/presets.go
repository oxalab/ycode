package interactive

// presets.go: choosing the session's agent preset from inside the TUI (ycode
// addition; pi has no presets). The preset can be toggled (alt+p, /preset <id>)
// only while the session has no messages — each switch replaces the empty
// session with a fresh one pinned to the new preset (nothing is on disk yet:
// sessions flush with the first assistant reply). After the first message the
// preset is locked; /new starts a fresh session under the same preset.

import (
	"fmt"
	"strings"

	core "ycode/packages/coding-agent/src/core"
)

const presetLockedNotice = "Preset is locked after the first message — /new starts a fresh session"

// presetDirs returns the agent dir and cwd presets are read from.
func (o *Orchestrator) presetDirs() (agentDir, cwd string) {
	if o.runtime != nil {
		cwd = o.runtime.Cwd()
		if s := o.runtime.Services(); s != nil {
			agentDir = s.AgentDir
		}
	}
	if cwd == "" && o.session != nil && o.session.SessionManager != nil {
		cwd = o.session.SessionManager.GetCwd()
	}
	if agentDir == "" {
		agentDir = core.GetAgentDir()
	}
	return agentDir, cwd
}

// loadPresetCatalog loads built-in + custom presets (warnings are dropped
// here; they surface at runtime creation).
func (o *Orchestrator) loadPresetCatalog() map[string]core.Preset {
	agentDir, cwd := o.presetDirs()
	all, _ := core.LoadPresets(agentDir, cwd)
	return all
}

// currentPresetID is the pinned preset of the live session ("" if none).
func (o *Orchestrator) currentPresetID() string {
	if o.session == nil || o.session.SessionManager == nil {
		return ""
	}
	if p := o.session.SessionManager.GetPreset(); p != nil {
		return p.ID
	}
	return ""
}

// presetLocked reports whether the session already has messages (then the
// preset can no longer change).
func (o *Orchestrator) presetLocked() bool {
	if o.session == nil || o.session.SessionManager == nil {
		return true
	}
	return len(o.session.SessionManager.BuildSessionContext().Messages) > 0
}

// replaceSessionWithPreset starts a fresh session pinned to p and rebinds the
// UI. A seam so tests can observe the switch without a full runtime.
func (o *Orchestrator) replaceSessionWithPreset(p *core.Preset) error {
	if o.replacePresetFn != nil {
		return o.replacePresetFn(p)
	}
	if o.runtime == nil {
		return fmt.Errorf("no runtime")
	}
	result, err := o.runtime.NewSession(&core.NewSessionRuntimeOptions{Preset: p})
	if err != nil {
		return err
	}
	if result == nil || result.Cancelled {
		return fmt.Errorf("cancelled")
	}
	o.rebindSession()
	return nil
}

// switchPreset moves the (still empty) session to preset id. Called under the
// render lock (slash/keybinding); the session replacement runs on a goroutine
// like /new, and the notice is added via Mutate when it completes. sync=true
// runs inline (tests).
func (o *Orchestrator) switchPreset(id string, sync bool) {
	if o.presetLocked() {
		o.addNotice(o.th.Fg("warning", presetLockedNotice))
		return
	}
	all := o.loadPresetCatalog()
	if _, ok := all[id]; !ok {
		o.addNotice(o.th.Fg("warning", fmt.Sprintf("Unknown preset %q. Available: %s",
			id, strings.Join(core.SortedPresetIDs(all), ", "))))
		return
	}
	p, _ := core.ResolvePreset(id, all)
	draft := o.editor.GetText()
	run := func() {
		if err := o.replaceSessionWithPreset(&p); err != nil {
			o.engine.Mutate(func() {
				o.addNotice(o.th.Fg("error", "Could not switch preset: "+err.Error()))
			})
			return
		}
		o.engine.Mutate(func() {
			if o.editor.GetText() == "" && draft != "" {
				o.editor.SetText(draft)
			}
			o.addNotice(o.th.Fg("dim", "preset: "+p.ID+" — "+core.PresetSummary(p)))
		})
		o.engine.RequestRender()
	}
	if sync {
		run()
		return
	}
	go run()
}

// newSessionOptions is what /new passes: the current session's pinned preset
// carries over (nil options when nothing is pinned).
func (o *Orchestrator) newSessionOptions() *core.NewSessionRuntimeOptions {
	if o.session == nil || o.session.SessionManager == nil {
		return nil
	}
	if p := o.session.SessionManager.GetPreset(); p != nil {
		return &core.NewSessionRuntimeOptions{Preset: p}
	}
	return nil
}

// nextPresetID returns the preset after current in toggle order (wrapping).
func nextPresetID(all map[string]core.Preset, current string) string {
	ids := core.SortedPresetIDs(all)
	if len(ids) == 0 {
		return core.DefaultPreset
	}
	for i, id := range ids {
		if id == current {
			return ids[(i+1)%len(ids)]
		}
	}
	return ids[0]
}

// cyclePreset is the alt+p (app.preset.cycle) handler.
func (o *Orchestrator) cyclePreset() {
	if o.presetLocked() {
		o.addNotice(o.th.Fg("warning", presetLockedNotice))
		return
	}
	o.switchPreset(nextPresetID(o.loadPresetCatalog(), o.currentPresetID()), o.syncPresetSwitch)
}

// cmdPreset handles "/preset [id]": no arg shows the current preset + lock
// state; with an id it switches (if unlocked).
func (o *Orchestrator) cmdPreset(arg string) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		cur := o.currentPresetID()
		if cur == "" {
			cur = core.DefaultPreset
		}
		state := "unlocked — alt+p or /preset <id> to switch"
		if o.presetLocked() {
			state = "locked (session has messages)"
		}
		summary := ""
		if p := o.session.SessionManager.GetPreset(); p != nil {
			summary = " — " + core.PresetSummary(*p)
		}
		o.addNotice("Preset: "+cur+summary, o.th.Fg("dim", state))
		return
	}
	o.switchPreset(arg, o.syncPresetSwitch)
}

// presetIDCompletions lists preset ids for /preset argument autocomplete.
func presetIDCompletions(agentDir, cwd string) []string {
	all, _ := core.LoadPresets(agentDir, cwd)
	return core.SortedPresetIDs(all)
}
