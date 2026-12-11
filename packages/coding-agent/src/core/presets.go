package ycode

// Agent presets ("modes"): a named bundle of tools, skills, extensions and a
// system-prompt tweak, chosen once when a session starts and pinned (as a full
// copy) in the session header for the rest of that session's life.
//
// Built-ins: forge (default — identical to having no preset) and bare.
// Custom presets live in <agentDir>/presets.json and <cwd>/.ycode/presets.json
// (project wins), modelled on pi's examples/extensions/preset.ts.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"ycode/packages/coding-agent/src/config"
	"ycode/packages/coding-agent/src/core/extensions"
)

const (
	PresetForge   = "forge"
	PresetBare    = "bare"
	DefaultPreset = PresetForge
	PresetsFile   = "presets.json"

	PresetPromptAppend  = "append"
	PresetPromptReplace = "replace"
)

// PresetPrompt tweaks the system prompt: "append" adds Text after the base
// prompt, "replace" swaps the base prompt for Text.
type PresetPrompt struct {
	Mode string `json:"mode"`
	Text string `json:"text"`
}

// Preset is both the presets.json entry and the pinned session copy. The
// pointer slices separate "omitted" (nil: inherit from base / load everything)
// from "[]" (none).
type Preset struct {
	ID          string        `json:"id"`
	Description string        `json:"description,omitempty"`
	Base        string        `json:"base,omitempty"`
	Tools       *[]string     `json:"tools,omitempty"`
	Skills      *[]string     `json:"skills,omitempty"`
	Extensions  *[]string     `json:"extensions,omitempty"`
	MCP         *[]string     `json:"mcp,omitempty"` // reserved; ignored until the MCP client exists
	Prompt      *PresetPrompt `json:"prompt,omitempty"`
}

func strs(v ...string) *[]string { s := append([]string{}, v...); return &s }

// BuiltinPresets returns fresh copies of the built-in presets.
func BuiltinPresets() map[string]Preset {
	return map[string]Preset{
		PresetForge: {
			ID:          PresetForge,
			Description: "Full toolbox (default)",
		},
		PresetBare: {
			ID:          PresetBare,
			Description: "Minimal: bash + read, no skills or extensions",
			Tools:       strs("bash", "read"),
			Skills:      strs(),
			Extensions:  strs(),
			Prompt: &PresetPrompt{
				Mode: PresetPromptReplace,
				Text: "You are a minimal coding assistant. Use bash and read; be brief.",
			},
		},
	}
}

// LoadPresets returns built-ins plus custom presets from the user file
// (<agentDir>/presets.json) and the project file (<cwd>/.ycode/presets.json);
// the project file wins on id clashes. Problems become warnings, never errors.
func LoadPresets(agentDir, cwd string) (map[string]Preset, []string) {
	all := BuiltinPresets()
	var warnings []string
	paths := []string{}
	if agentDir != "" {
		paths = append(paths, filepath.Join(agentDir, PresetsFile))
	}
	if cwd != "" {
		paths = append(paths, filepath.Join(cwd, config.ConfigDirName, PresetsFile))
	}
	builtins := BuiltinPresets()
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			if !os.IsNotExist(err) {
				warnings = append(warnings, fmt.Sprintf("presets: cannot read %s: %v", p, err))
			}
			continue
		}
		var file map[string]Preset
		if err := json.Unmarshal(data, &file); err != nil {
			warnings = append(warnings, fmt.Sprintf("presets: invalid JSON in %s: %v", p, err))
			continue
		}
		ids := make([]string, 0, len(file))
		for id := range file {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			if _, isBuiltin := builtins[id]; isBuiltin {
				warnings = append(warnings, fmt.Sprintf("presets: %s: %q is a built-in preset and cannot be redefined", p, id))
				continue
			}
			pr := file[id]
			pr.ID = id
			if pr.Base == "" {
				pr.Base = PresetForge
			}
			if _, ok := builtins[pr.Base]; !ok {
				warnings = append(warnings, fmt.Sprintf("presets: %s: %q has unknown base %q (using forge)", p, id, pr.Base))
				pr.Base = PresetForge
			}
			if pr.Prompt != nil && pr.Prompt.Mode != PresetPromptAppend && pr.Prompt.Mode != PresetPromptReplace {
				warnings = append(warnings, fmt.Sprintf("presets: %s: %q prompt mode %q is not append|replace (using append)", p, id, pr.Prompt.Mode))
				pr.Prompt.Mode = PresetPromptAppend
			}
			all[id] = pr
		}
	}
	return all, warnings
}

// ResolvePreset flattens preset id (with base inheritance) into a
// self-contained copy suitable for pinning. An unknown id falls back to forge
// with a warning.
func ResolvePreset(id string, all map[string]Preset) (Preset, string) {
	warn := ""
	p, ok := all[id]
	if !ok {
		if id != "" {
			warn = fmt.Sprintf("Unknown preset %q, using %q", id, DefaultPreset)
		}
		return BuiltinPresets()[DefaultPreset], warn
	}
	if p.Base == "" {
		return clonePreset(p), warn
	}
	base := BuiltinPresets()[p.Base]
	out := clonePreset(p)
	out.Base = ""
	if out.Description == "" {
		out.Description = base.Description
	}
	if out.Tools == nil {
		out.Tools = cloneStrs(base.Tools)
	}
	if out.Skills == nil {
		out.Skills = cloneStrs(base.Skills)
	}
	if out.Extensions == nil {
		out.Extensions = cloneStrs(base.Extensions)
	}
	if out.MCP == nil {
		out.MCP = cloneStrs(base.MCP)
	}
	if out.Prompt == nil && base.Prompt != nil {
		pp := *base.Prompt
		out.Prompt = &pp
	}
	return out, warn
}

// SelectPresetID picks the preset for a new session: flag, then the
// defaultPreset setting, then forge.
func SelectPresetID(flag, setting string) string {
	if flag != "" {
		return flag
	}
	if setting != "" {
		return setting
	}
	return DefaultPreset
}

func cloneStrs(s *[]string) *[]string {
	if s == nil {
		return nil
	}
	return strs(*s...)
}

func clonePreset(p Preset) Preset {
	out := p
	out.Tools = cloneStrs(p.Tools)
	out.Skills = cloneStrs(p.Skills)
	out.Extensions = cloneStrs(p.Extensions)
	out.MCP = cloneStrs(p.MCP)
	if p.Prompt != nil {
		pp := *p.Prompt
		out.Prompt = &pp
	}
	return out
}

// ExtensionName is the name a preset's extensions allowlist matches: the file
// name without extension, or the parent directory for index.* entry points.
func ExtensionName(path string) string {
	base := filepath.Base(path)
	name := strings.TrimSuffix(base, filepath.Ext(base))
	if name == "index" {
		return filepath.Base(filepath.Dir(path))
	}
	return name
}

// underAnyPath reports whether p is one of roots or lives below one of them.
// Used to keep resources the user loaded explicitly on the command line.
func underAnyPath(p string, roots []string) bool {
	cp := filepath.Clean(p)
	for _, r := range roots {
		if r == "" {
			continue
		}
		cr := filepath.Clean(r)
		if abs, err := filepath.Abs(cr); err == nil {
			cr = abs
		}
		if abs, err := filepath.Abs(cp); err == nil {
			cp = abs
		}
		if strings.EqualFold(cp, cr) || strings.HasPrefix(strings.ToLower(cp), strings.ToLower(cr)+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func allowSet(names []string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// PresetSkillsFilter returns a SkillsOverride keeping only skills named in
// allow, plus anything under keepPaths (CLI --skill paths).
func PresetSkillsFilter(allow []string, keepPaths []string) func(*LoadSkillsResult) *LoadSkillsResult {
	set := allowSet(allow)
	return func(in *LoadSkillsResult) *LoadSkillsResult {
		if in == nil {
			return in
		}
		out := &LoadSkillsResult{Diagnostics: in.Diagnostics}
		for _, s := range in.Skills {
			if set[s.Name] || underAnyPath(s.FilePath, keepPaths) {
				out.Skills = append(out.Skills, s)
			}
		}
		return out
	}
}

// PresetExtensionsFilter returns an ExtensionsOverride keeping only extensions
// whose ExtensionName is in allow, plus anything under keepPaths (CLI -e
// paths) and inline (non-file) extensions.
func PresetExtensionsFilter(allow []string, keepPaths []string) func(*extensions.LoadExtensionsResult) *extensions.LoadExtensionsResult {
	set := allowSet(allow)
	return func(in *extensions.LoadExtensionsResult) *extensions.LoadExtensionsResult {
		if in == nil {
			return in
		}
		out := *in
		out.Extensions = nil
		for _, e := range in.Extensions {
			if strings.HasPrefix(e.Path, "<") || set[ExtensionName(e.Path)] || underAnyPath(e.Path, keepPaths) {
				out.Extensions = append(out.Extensions, e)
			}
		}
		return &out
	}
}
