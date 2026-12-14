package ycode

import (
	"os"
	"path/filepath"
	"sort"
)

// ListPresetCandidates returns the skill and extension names a preset could
// allow, from plain resource resolution (independent of any preset filter).
// Nothing is executed: extensions are named from their resolved paths without
// loading, skills are parsed from SKILL.md files, and missing packages are
// skipped rather than installed.
func ListPresetCandidates(cwd, agentDir string, sm *SettingsManager) (skills, exts []string) {
	if sm == nil {
		sm = NewSettingsManagerFromDirs(cwd, agentDir)
	}
	pm := NewDefaultPackageManager(PackageManagerOptions{Cwd: cwd, AgentDir: agentDir, SettingsManager: sm})
	rp, err := pm.Resolve(func(string) (MissingSourceAction, error) { return MissingSourceSkip, nil })
	if err != nil || rp == nil {
		rp = &ResolvedPaths{}
	}

	extSet := map[string]bool{}
	for _, e := range rp.Extensions {
		if e.Enabled {
			extSet[ExtensionName(e.Path)] = true
		}
	}
	var skillPaths []string
	for _, s := range rp.Skills {
		if !s.Enabled {
			continue
		}
		p := s.Path
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			if _, err := os.Stat(filepath.Join(p, "SKILL.md")); err == nil {
				p = filepath.Join(p, "SKILL.md")
			}
		}
		skillPaths = append(skillPaths, p)
	}
	skillSet := map[string]bool{}
	if len(skillPaths) > 0 {
		res := LoadSkills(LoadSkillsOptions{Cwd: cwd, AgentDir: agentDir, SkillPaths: skillPaths})
		for _, s := range res.Skills {
			skillSet[s.Name] = true
		}
	}
	return sortedKeys(skillSet), sortedKeys(extSet)
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
