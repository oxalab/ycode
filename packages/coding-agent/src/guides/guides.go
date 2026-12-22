// Package guides ships ycode's own documentation inside the binary and writes
// it to disk, so the agent can open it with its read tool. The content
// describes what the Go extension host really supports, which is a subset of
// pi's API; guides_test.go checks it against the live host.
package guides

import (
	"bytes"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

//go:embed extensions.md presets.md examples/*.ts
var files embed.FS

// Paths of the shipped files, relative to the guides directory.
const (
	DirName       = "guides"
	ExtensionsDoc = "extensions.md"
	PresetsDoc    = "presets.md"
	ExamplesDir   = "examples"
)

// Ensure writes the guides to <agentDir>/guides and returns that directory.
// Files whose content already matches are left alone, so a new ycode version
// (or a stray edit) is corrected without rewriting everything on each start.
func Ensure(agentDir string) (string, error) {
	dir := filepath.Join(agentDir, DirName)
	err := fs.WalkDir(files, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(dir, filepath.FromSlash(name))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		want, err := files.ReadFile(name)
		if err != nil {
			return err
		}
		if got, err := os.ReadFile(target); err == nil && bytes.Equal(got, want) {
			return nil
		}
		return os.WriteFile(target, want, 0o644)
	})
	if err != nil {
		return "", fmt.Errorf("write guides: %w", err)
	}
	return dir, nil
}
