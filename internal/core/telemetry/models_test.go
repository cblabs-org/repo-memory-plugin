/*
 * repo-memory-plugin (c) 2026 cblabs-org
 * https://github.com/cblabs-org/repo-memory-plugin
 * SPDX-License-Identifier: Apache-2.0
 */

package telemetry_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cblabs-org/repo-memory-plugin/internal/core/telemetry"
)

func TestParseModelsOutput_AndValidate(t *testing.T) {
	raw := `Fetching available models...
gemini-4-neon-high	Gemini 4 Neon (High)
gemini-4-carbon-low	Gemini 4 Carbon (Low)
gemini-4-hydrogen-low	Gemini 4 Hydrogen (Low)
claude-sonnet-5-5-low	Claude Sonnet 5.5 (Low)
`
	models := telemetry.ParseModelsOutput([]byte(raw))
	if len(models) != 4 {
		t.Fatalf("expected 4 parsed models, got %d (%+v)", len(models), models)
	}
	if models[0].ID != "gemini-4-neon-high" || models[0].Label != "Gemini 4 Neon (High)" {
		t.Errorf("unexpected first model: %+v", models[0])
	}

	if !telemetry.ValidateModelName("gemini-4-hydrogen-low", models) {
		t.Error("expected ID match to validate")
	}
	if !telemetry.ValidateModelName("gemini 4 carbon (low)", models) {
		t.Error("expected case-insensitive label match to validate")
	}
	if telemetry.ValidateModelName("Gemini 3.8 Flash (High)", models) {
		t.Error("expected retired model to fail validation")
	}
	if telemetry.ValidateModelName("", models) {
		t.Error("expected empty model to return false")
	}
}

func TestModelsHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MODELS_HELPER") != "1" {
		return
	}
	args := os.Args
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 {
		os.Exit(2)
	}
	if outFile := os.Getenv("GO_MODELS_CAPTURE_FILE"); outFile != "" {
		record := fmt.Sprintf("ARGS=%s\nHOME=%s\nINTERNAL=%s\n",
			strings.Join(args[sep+1:], "|"),
			os.Getenv("HOME"),
			os.Getenv("REPO_MEMORY_INTERNAL"),
		)
		_ = os.WriteFile(outFile, []byte(record), 0o644)
	}
	fmt.Print("Fetching available models...\ngemini-4-neon-low\tGemini 4 Neon (Low)\n")
	os.Exit(0)
}

func TestListAvailableModels_Isolated(t *testing.T) {
	dataDir := t.TempDir()
	captureFile := filepath.Join(t.TempDir(), "models-capture.txt")

	t.Setenv("GO_WANT_MODELS_HELPER", "1")
	t.Setenv("GO_MODELS_CAPTURE_FILE", captureFile)

	restoreLook := telemetry.SetLookPathForTesting(func(string) (string, error) {
		return "/fake/agy", nil
	})
	defer restoreLook()

	restoreExec := telemetry.SetExecCommandForTesting(func(ctx context.Context, name string, args ...string) *exec.Cmd {
		helperArgs := append([]string{"-test.run=TestModelsHelperProcess", "--", name}, args...)
		return exec.CommandContext(ctx, os.Args[0], helperArgs...)
	})
	defer restoreExec()

	models, err := telemetry.ListAvailableModels(context.Background(), dataDir)
	if err != nil {
		t.Fatalf("ListAvailableModels failed: %v", err)
	}
	if len(models) != 1 || models[0].ID != "gemini-4-neon-low" {
		t.Fatalf("unexpected models: %+v", models)
	}

	captured, err := os.ReadFile(captureFile)
	if err != nil {
		t.Fatalf("reading capture: %v", err)
	}
	got := string(captured)
	if !strings.Contains(got, "--log-file|"+os.DevNull+"|models") {
		t.Errorf("expected --log-file %s models, got:\n%s", os.DevNull, got)
	}
	if !strings.Contains(got, "HOME="+filepath.Join(dataDir, "agy-home")+"\n") {
		t.Errorf("expected isolated HOME, got:\n%s", got)
	}
	if !strings.Contains(got, "INTERNAL=1\n") {
		t.Errorf("expected REPO_MEMORY_INTERNAL=1, got:\n%s", got)
	}
}
