package ycode

// Agent presets ("modes"): a named bundle of tools, skills, extensions and a
// system-prompt tweak, chosen once when a session starts and pinned (as a full
// copy) in the session header for the rest of that session's life.
//
// Built-ins: forge (default — identical to having no preset), bare, and
// workshop (forge plus a guide for extending ycode itself).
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
	PresetForge    = "forge"
	PresetBare     = "bare"
	PresetWorkshop = "workshop"
	DefaultPreset  = PresetForge
	PresetsFile    = "presets.json"

	PresetSourceBuiltin = "builtin"
	PresetSourceUser    = "user"
	PresetSourceProject = "project"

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
	ID          string        `json:"id,omitempty"`
	Source      string        `json:"-"` // builtin | user | project (not persisted)
	Description string        `json:"description,omitempty"`
	Base        string        `json:"base,omitempty"`
	Tools       *[]string     `json:"tools,omitempty"`
	Skills      *[]string     `json:"skills,omitempty"`
	Extensions  *[]string     `json:"extensions,omitempty"`
	MCP         *[]string     `json:"mcp,omitempty"` // reserved; ignored until the MCP client exists
	Prompt      *PresetPrompt `json:"prompt,omitempty"`
}

func strs(v ...string) *[]string { s := append([]string{}, v...); return &s }

// workshopPrompt names the guides by their section in the base prompt rather
// than by path: it is pinned in the session header, where a path would go stale.
const workshopPrompt = `You are in the workshop: besides normal coding, you help the user extend ycode itself with tools, slash commands, event handlers and presets.

When asked for one of these:
- First read the guide listed under "Ycode documentation" and the closest example. Use only what the guide lists.
- Write each extension as a single .ts file in .ycode/extensions/ under the current working directory. Use the ycode agent directory's extensions/ folder only if the user wants it in every project.
- A tool's execute function must not be async.
- Presets go in presets.json, as the presets guide describes. Keep the entries already there.
- Never read or change auth.json or models.json in the ycode agent directory.
- You can't reload ycode yourself. When an extension is ready, ask the user to run /reload and say how to try it. If /reload reports an error, fix the file. New or edited presets apply to new sessions only.`

// BuiltinPresetIDs lists the built-ins in display and cycle order.
func BuiltinPresetIDs() []string {
	return []string{PresetForge, PresetBare, PresetWorkshop}
}

// BuiltinPresets returns fresh copies of the built-in presets.
func BuiltinPresets() map[string]Preset {
	return map[string]Preset{
		PresetForge: {
			ID:          PresetForge,
			Source:      PresetSourceBuiltin,
			Description: "Full toolbox (default)",
		},
		PresetBare: {
			ID:          PresetBare,
			Source:      PresetSourceBuiltin,
			Description: "Minimal: bash + read, no skills or extensions",
			Tools:       strs("bash", "read"),
			Skills:      strs(),
			Extensions:  strs(),
			Prompt: &PresetPrompt{
				Mode: PresetPromptReplace,
				Text: "You are a minimal coding assistant. Use bash and read; be brief.",
			},
		},
		PresetWorkshop: {
			ID:          PresetWorkshop,
			Source:      PresetSourceBuiltin,
			Description: "Full toolbox plus a guide for extending ycode",
			Prompt:      &PresetPrompt{Mode: PresetPromptAppend, Text: workshopPrompt},
		},
	}
}

// LoadPresets returns built-ins plus custom presets from the user file
// (<agentDir>/presets.json) and the project file (<cwd>/.ycode/presets.json);
// the project file wins on id clashes. Problems become warnings, never errors.
func LoadPresets(agentDir, cwd string) (map[string]Preset, []string) {
	all := BuiltinPresets()
	var warnings []string
	type scoped struct{ path, scope string }
	paths := []scoped{}
	if agentDir != "" {
		paths = append(paths, scoped{PresetFilePath(PresetSourceUser, agentDir, cwd), PresetSourceUser})
	}
	if cwd != "" {
		paths = append(paths, scoped{PresetFilePath(PresetSourceProject, agentDir, cwd), PresetSourceProject})
	}
	builtins := BuiltinPresets()
	for _, sp := range paths {
		p := sp.path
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
			pr.Source = sp.scope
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

// PresetFilePath is the presets.json for a scope ("user" → <agentDir>,
// "project" → <cwd>/.ycode).
func PresetFilePath(scope, agentDir, cwd string) string {
	if scope == PresetSourceProject {
		return filepath.Join(cwd, config.ConfigDirName, PresetsFile)
	}
	return filepath.Join(agentDir, PresetsFile)
}

func readPresetFile(path string) (map[string]json.RawMessage, error) {
	m := map[string]json.RawMessage{}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return m, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return m, nil
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("invalid JSON in %s: %w", path, err)
	}
	return m, nil
}

func writePresetFile(path string, m map[string]json.RawMessage) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

// SavePreset writes p (keyed by p.ID) into the presets file at path, keeping
// every other entry untouched. Built-in ids are refused.
func SavePreset(path string, p Preset) error {
	if p.ID == "" {
		return fmt.Errorf("preset id is required")
	}
	if _, ok := BuiltinPresets()[p.ID]; ok {
		return fmt.Errorf("%q is a built-in preset and cannot be redefined", p.ID)
	}
	m, err := readPresetFile(path)
	if err != nil {
		return err
	}
	entry := clonePreset(p)
	entry.ID = ""
	entry.Source = ""
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	m[p.ID] = raw
	return writePresetFile(path, m)
}

// DeletePreset removes id from the presets file at path (no-op if absent).
func DeletePreset(path, id string) error {
	if _, ok := BuiltinPresets()[id]; ok {
		return fmt.Errorf("%q is a built-in preset and cannot be deleted", id)
	}
	m, err := readPresetFile(path)
	if err != nil {
		return err
	}
	if _, ok := m[id]; !ok {
		return nil
	}
	delete(m, id)
	return writePresetFile(path, m)
}

// SortedPresetIDs lists ids with built-ins first (BuiltinPresetIDs), then customs
// alphabetically — the order the toggle cycles through.
func SortedPresetIDs(all map[string]Preset) []string {
	ids := []string{}
	for _, b := range BuiltinPresetIDs() {
		if _, ok := all[b]; ok {
			ids = append(ids, b)
		}
	}
	var custom []string
	for id, p := range all {
		if p.Source != PresetSourceBuiltin {
			custom = append(custom, id)
		}
	}
	sort.Strings(custom)
	return append(ids, custom...)
}

// PresetSummary is a one-line description of what a (resolved) preset gives:
// "bash, read · no skills · no extensions".
func PresetSummary(p Preset) string {
	part := func(label string, v *[]string) string {
		switch {
		case v == nil:
			return "all " + label
		case len(*v) == 0:
			return "no " + label
		default:
			return strings.Join(*v, ", ")
		}
	}
	tools := "default tools"
	if p.Tools != nil {
		tools = part("tools", p.Tools)
	}
	s := tools + " · " + part("skills", p.Skills) + " · " + part("extensions", p.Extensions)
	if p.Prompt != nil && p.Prompt.Text != "" {
		s += " · prompt " + p.Prompt.Mode
	}
	return s
}
