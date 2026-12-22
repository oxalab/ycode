package ycode

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"ycode/packages/coding-agent/src/guides"
)

// Every path the prompt names must exist; without a guides directory the
// section is left out entirely.
func TestSystemPromptGuidesSection(t *testing.T) {
	dir, err := guides.Ensure(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	prompt := BuildSystemPrompt(BuildSystemPromptOptions{Cwd: "/p", GuidesDir: dir})
	_, section, ok := strings.Cut(prompt, "Ycode documentation")
	if !ok {
		t.Fatalf("no documentation section:\n%s", prompt)
	}
	paths := regexp.MustCompile(`(?m)^- (?:Extensions|Presets|Example extensions): (.+)$`).FindAllStringSubmatch(section, -1)
	if len(paths) != 3 {
		t.Fatalf("paths = %v, want 3", paths)
	}
	for _, p := range paths {
		if strings.Contains(p[1], `\`) {
			t.Errorf("path %q should use forward slashes", p[1])
		}
		if _, err := os.Stat(p[1]); err != nil {
			t.Errorf("prompt names a missing file: %v", err)
		}
	}

	if got := BuildSystemPrompt(BuildSystemPromptOptions{Cwd: "/p"}); strings.Contains(got, "Ycode documentation") {
		t.Errorf("empty GuidesDir must drop the section:\n%s", got)
	}
}
