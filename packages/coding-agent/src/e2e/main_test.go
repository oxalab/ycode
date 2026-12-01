package e2e

// The e2e package is black-box: it shells out to the REAL compiled ycode
// binary (built once here in TestMain) and drives it over its actual user
// interfaces — RPC JSON lines on stdin/stdout, print mode on stdout, stderr
// diagnostics, exit codes. No production package is imported. A local
// scripted HTTP server (wire_test.go) stands in for the LLM provider wire:
// models.json gets a custom "openai-completions" provider pointing at it, so
// agent turns run fully offline. Sandboxes live under t.TempDir()
// (YCODE_CODING_AGENT_DIR redirects every config path) — the real ~/.ycode is
// never touched.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// binaryPath is the compiled ycode binary (set by TestMain).
var binaryPath string

// moduleRoot is the repo root (the go build working directory).
var moduleRoot string

func TestMain(m *testing.M) {
	// Locate the module root by walking up from this file to go.mod.
	_, thisFile, _, _ := runtime.Caller(0)
	root := filepath.Dir(thisFile) // .../src/e2e
	for {
		parent := filepath.Dir(root)
		if _, err := os.Stat(filepath.Join(root, "go.mod")); err == nil {
			break
		} else if parent == root {
			fmt.Fprintln(os.Stderr, "e2e: cannot locate module root (go.mod)")
			os.Exit(1)
		}
		root = parent
	}
	moduleRoot = root

	dir, err := os.MkdirTemp("", "ycode-e2e-build")
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		os.Exit(1)
	}

	name := "ycode"
	if runtime.GOOS == "windows" {
		name = "ycode.exe"
	}
	binaryPath = filepath.Join(dir, name)

	// runtime.GOROOT()-anchored go binary — immune to harness PATH corruption.
	goBin := filepath.Join(runtime.GOROOT(), "bin", "go"+exeSuffix())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	cmd := exec.CommandContext(ctx, goBin, "build", "-o", binaryPath, "./cmd/ycode")
	cmd.Dir = root
	out, buildErr := cmd.CombinedOutput()
	cancel()
	if buildErr != nil {
		fmt.Fprintf(os.Stderr, "e2e: go build ./cmd/ycode failed: %v\n%s\n", buildErr, out)
		os.Exit(1)
	}

	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}
