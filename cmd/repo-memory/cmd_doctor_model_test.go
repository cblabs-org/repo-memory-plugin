/*
 * repo-memory-plugin (c) 2026 cblabs-org
 * https://github.com/cblabs-org/repo-memory-plugin
 * SPDX-License-Identifier: Apache-2.0
 */

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cblabs-org/repo-memory-plugin/internal/core/config"
	"github.com/cblabs-org/repo-memory-plugin/internal/core/telemetry"
)

func TestDoctorModelsHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_DOCTOR_MODELS_HELPER") != "1" {
		return
	}
	fmt.Print("Fetching available models...\ngemini-4-neon-low\tGemini 4 Neon (Low)\n")
	os.Exit(0)
}

func TestRunDoctor_ValidatesPinnedHousekeepingModelOnlyWhenSet(t *testing.T) {
	t.Run("skips agy models when no model is pinned", func(t *testing.T) {
		dataDir := t.TempDir()
		repoDir := t.TempDir()
		t.Setenv("REPO_MEMORY_DATA_DIR", dataDir)
		t.Setenv("REPO_MEMORY_HOUSEKEEPING_MODEL", "")
		t.Setenv("HOME", t.TempDir())

		var execCalls atomic.Int32
		restoreLook := telemetry.SetLookPathForTesting(func(string) (string, error) {
			execCalls.Add(1)
			return "/fake/agy", nil
		})
		defer restoreLook()

		buf := &bytes.Buffer{}
		doctorCmd.SetOut(buf)
		doctorCmd.SetErr(buf)
		if err := RunDoctor(doctorCmd, repoDir); err != nil {
			t.Fatalf("RunDoctor failed: %v", err)
		}
		if execCalls.Load() != 0 {
			t.Errorf("expected 0 agy models calls when housekeeping_model is unset, got %d", execCalls.Load())
		}
	})

	t.Run("warns when pinned housekeeping_model is retired", func(t *testing.T) {
		dataDir := t.TempDir()
		repoDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dataDir, "config.yaml"), []byte("enabled: true\nhousekeeping_model: Gemini 3.8 Flash (High)\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := config.LoadMachineConfig(dataDir); err != nil {
			t.Fatal(err)
		}

		t.Setenv("REPO_MEMORY_DATA_DIR", dataDir)
		t.Setenv("REPO_MEMORY_HOUSEKEEPING_MODEL", "")
		t.Setenv("HOME", t.TempDir())
		t.Setenv("GO_WANT_DOCTOR_MODELS_HELPER", "1")

		restoreLook := telemetry.SetLookPathForTesting(func(string) (string, error) {
			return "/fake/agy", nil
		})
		defer restoreLook()

		restoreExec := telemetry.SetExecCommandForTesting(func(ctx context.Context, name string, args ...string) *exec.Cmd {
			helperArgs := append([]string{"-test.run=TestDoctorModelsHelperProcess", "--", name}, args...)
			return exec.CommandContext(ctx, os.Args[0], helperArgs...)
		})
		defer restoreExec()

		buf := &bytes.Buffer{}
		doctorCmd.SetOut(buf)
		doctorCmd.SetErr(buf)
		if err := RunDoctor(doctorCmd, repoDir); err != nil {
			t.Fatalf("RunDoctor failed: %v", err)
		}
		if !strings.Contains(buf.String(), `Configured housekeeping_model "Gemini 3.8 Flash (High)" is not in available agy models`) {
			t.Errorf("expected stale model warning in doctor output, got:\n%s", buf.String())
		}
	})
}
