package main

// Agent-preset glue for the runtime factory: decide which preset a session
// runs under (pinned copy → parent session's copy → flag/setting/forge) and
// translate it into resource-loader options and the tool allowlist. CLI flags
// always win over the preset's corresponding part.

import (
	core "ycode/packages/coding-agent/src/core"
	cli "ycode/packages/coding-agent/src/cli"
)

// resolveSessionPreset returns the preset the session runs under, pinning a
// freshly resolved one in the header when the session has none yet.
func resolveSessionPreset(
	sm *core.SessionManager,
	flagPreset, settingPreset, agentDir, cwd string,
) (core.Preset, []string) {
	if p := sm.GetPreset(); p != nil {
		return *p, nil
	}
	if h := sm.GetHeader(); h != nil && h.ParentSession != "" {
		if ph := core.ReadSessionHeader(h.ParentSession); ph != nil && ph.Preset != nil {
			sm.SetPreset(ph.Preset)
			return *ph.Preset, nil
		}
	}
	all, warnings := core.LoadPresets(agentDir, cwd)
	p, warn := core.ResolvePreset(core.SelectPresetID(flagPreset, settingPreset), all)
	if warn != "" {
		warnings = append(warnings, warn)
	}
	sm.SetPreset(&p)
	return p, warnings
}

// applyPresetToLoader folds the preset's skills/extensions/prompt into the
// resource-loader options. Explicit -e / --skill paths are never filtered out,
// and --no-skills / --no-extensions / --system-prompt still apply.
func applyPresetToLoader(p core.Preset, parsed cli.Args, lo *core.DefaultResourceLoaderOptions) {
	if p.Skills != nil {
		if len(*p.Skills) == 0 {
			lo.NoSkills = true
		} else if !parsed.NoSkills {
			lo.SkillsOverride = core.PresetSkillsFilter(*p.Skills, lo.AdditionalSkillPaths)
		}
	}
	if p.Extensions != nil {
		if len(*p.Extensions) == 0 {
			lo.NoExtensions = true
		} else if !parsed.NoExtensions {
			lo.ExtensionsOverride = core.PresetExtensionsFilter(*p.Extensions, lo.AdditionalExtensionPaths)
		}
	}
	if p.Prompt != nil && p.Prompt.Text != "" {
		// Overrides (not the *Source fields) so the text is never stat'ed as a
		// path and a discovered APPEND_SYSTEM.md is not suppressed.
		text := p.Prompt.Text
		switch p.Prompt.Mode {
		case core.PresetPromptReplace:
			if parsed.SystemPrompt == "" {
				lo.SystemPromptOverride = func(string) string { return text }
			}
		default: // append
			lo.AppendSystemPromptOverride = func(base []string) []string {
				return append([]string{text}, base...)
			}
		}
	}
}

// presetTools returns the tool allowlist the preset imposes, or nil when the
// preset inherits the defaults or any tool flag was given (flags win).
func presetTools(p core.Preset, parsed cli.Args) []string {
	if p.Tools == nil || len(parsed.Tools) > 0 || parsed.NoTools || parsed.NoBuiltinTools {
		return nil
	}
	return append([]string{}, (*p.Tools)...) // non-nil: [] means "no tools"
}
