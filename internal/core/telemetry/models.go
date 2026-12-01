/*
 * repo-memory-plugin (c) 2026 cblabs-org
 *
 * https://github.com/cblabs-org/repo-memory-plugin
 *
 * SPDX-License-Identifier: Apache-2.0
 *
 * Module: internal/core/telemetry/models.go
 * Description: Discovers and validates available Antigravity models via an
 *              MCP-isolated `agy models` invocation.
 *
 * Exported Types / Functions:
 * - ModelInfo:             Represents an available model ID and display label.
 * - ParseModelsOutput():   Parses tab-separated `agy models` stdout lines.
 * - ListAvailableModels(): Executes isolated `agy models` and returns parsed entries.
 * - ValidateModelName():   Reports whether a model ID or label exists in available models.
 */

package telemetry

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// ModelInfo describes a model advertised by `agy models`.
type ModelInfo struct {
	ID    string `json:"id"`    // Machine-readable model identifier (e.g. "gemini-4-neon-low").
	Label string `json:"label"` // Human-readable model label (e.g. "Gemini 4 Neon (Low)").
}

// ParseModelsOutput parses `agy models` output lines formatted as `<id>\t<label>`,
// ignoring blank lines and non-tabular status headers (e.g. "Fetching available models...").
func ParseModelsOutput(data []byte) []ModelInfo {
	var models []ModelInfo
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		id, label, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		id = strings.TrimSpace(id)
		label = strings.TrimSpace(label)
		if id == "" || label == "" {
			continue
		}
		models = append(models, ModelInfo{ID: id, Label: label})
	}
	return models
}

// ListAvailableModels runs an MCP- and log-isolated `agy models` command and returns
// the models currently available to the CLI.
func ListAvailableModels(ctx context.Context, dataDir string) ([]ModelInfo, error) {
	cliBin := strings.TrimSpace(os.Getenv("ANTIGRAVITY_CLI_BIN"))
	if cliBin == "" {
		cliBin = "agy"
	}
	agyPath, err := lookPath(cliBin)
	if err != nil {
		return nil, fmt.Errorf("%s not found in PATH: %w", cliBin, err)
	}

	cmd := execCommand(ctx, agyPath, "--log-file", os.DevNull, "models")
	cmd.Stdin = strings.NewReader("")
	if isolatedHome, isoErr := PrepareIsolatedAgyHome(dataDir); isoErr == nil && isolatedHome != "" {
		cmd.Dir = isolatedHome
		cmd.Env = IsolatedAgyEnv(os.Environ(), isolatedHome)
	}

	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("executing agy models: %w", err)
	}
	return ParseModelsOutput(out), nil
}

// ValidateModelName reports whether model matches any entry's ID or Label (case-insensitively).
func ValidateModelName(model string, available []ModelInfo) bool {
	target := strings.TrimSpace(model)
	if target == "" {
		return false
	}
	for _, m := range available {
		if strings.EqualFold(target, strings.TrimSpace(m.ID)) ||
			strings.EqualFold(target, strings.TrimSpace(m.Label)) {
			return true
		}
	}
	return false
}
