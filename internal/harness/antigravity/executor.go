/*
 * repo-memory-plugin (c) 2026 cblabs-org
 *
 * https://github.com/cblabs-org/repo-memory-plugin
 *
 * SPDX-License-Identifier: Apache-2.0
 *
 * Module: internal/harness/antigravity/executor.go
 * Description: Implements the headless Antigravity CLI (agy) Housekeeper and
 *              MultiTurnHousekeeper for executing single-turn and warm multi-turn
 *              stream-json LLM housekeeping stages.
 *
 * Exported Types / Functions:
 * - Housekeeper: Executes single-turn and multi-turn LLM pipeline stages via agy.
 *
 *   Lifecycle:
 *   - NewHousekeeper(): Constructs a Housekeeper configured with dataDir, repoID, model, and timeout.
 *
 *   Housekeeper (harness.Housekeeper):
 *   - Run(): Executes a single pipeline stage invocation via agy --output-format stream-json.
 *
 *   MultiTurnHousekeeper (harness.MultiTurnHousekeeper):
 *   - RunMultiTurn(): Executes multiple sequential prompts in a single warm stream-json session.
 */

package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/cblabs-org/repo-memory-plugin/internal/core/config"
	"github.com/cblabs-org/repo-memory-plugin/internal/core/telemetry"
	"github.com/cblabs-org/repo-memory-plugin/internal/harness"
	packagingantigravity "github.com/cblabs-org/repo-memory-plugin/packaging/antigravity"
)

// DefaultHousekeepingEffort is the default model-agnostic reasoning effort passed to agy.
const DefaultHousekeepingEffort = "low"

// Housekeeper executes single-turn and warm multi-turn LLM pipeline stages via the agy CLI.
type Housekeeper struct {
	DataDir string     // Root data directory under which isolated runs/<RepoID> directories are created.
	RepoID  string     // Enrolled repository identifier used to scope the agy project and run directory.
	Model   string     // Optional model identifier passed to agy --model (empty lets agent/harness decide).
	Effort  string     // Reasoning effort passed to agy --effort (empty omits --effort).
	Timeout string     // Print timeout duration string passed to agy --print-timeout.
	mu      sync.Mutex // Guards Model and Effort if stale-model fallback latches them empty.
}

func normalizeEffort(raw string) string {
	trimmed := strings.TrimSpace(raw)
	switch strings.ToLower(trimmed) {
	case "none", "default", "off":
		return ""
	default:
		return trimmed
	}
}

// NewHousekeeper constructs a Housekeeper for dataDir and repoID, resolving model and effort
// from explicit args, environment variables, and <dataDir>/config.yaml, and leaving Model empty
// by default so the harness/agent tier controls model selection.
func NewHousekeeper(dataDir, repoID, model, timeout string) *Housekeeper {
	var mCfg config.MachineConfig
	if strings.TrimSpace(dataDir) != "" {
		if loaded, err := config.LoadMachineConfig(dataDir); err == nil {
			mCfg = loaded
		}
	}

	model = strings.TrimSpace(model)
	if model == "" {
		model = strings.TrimSpace(os.Getenv("REPO_MEMORY_HOUSEKEEPING_MODEL"))
	}
	if model == "" {
		model = strings.TrimSpace(mCfg.HousekeepingModel)
	}

	effort := DefaultHousekeepingEffort
	if envEffort, ok := os.LookupEnv("REPO_MEMORY_HOUSEKEEPING_EFFORT"); ok && strings.TrimSpace(envEffort) != "" {
		effort = normalizeEffort(envEffort)
	} else if strings.TrimSpace(mCfg.HousekeepingEffort) != "" {
		effort = normalizeEffort(mCfg.HousekeepingEffort)
	}

	if timeout == "" {
		timeout = "5m"
	}
	return &Housekeeper{
		DataDir: dataDir,
		RepoID:  repoID,
		Model:   model,
		Effort:  effort,
		Timeout: timeout,
	}
}

// _ verifies at compile time that Housekeeper satisfies harness.Housekeeper.
var _ harness.Housekeeper = (*Housekeeper)(nil)

// _ verifies at compile time that Housekeeper satisfies harness.MultiTurnHousekeeper.
var _ harness.MultiTurnHousekeeper = (*Housekeeper)(nil)

// streamInputUserEvent represents a single user turn event written to stdin in stream-json mode.
type streamInputUserEvent struct {
	Event   string `json:"event"` // Event type identifier (always "user").
	Message struct {
		Content string `json:"content"` // Prompt text for the turn.
	} `json:"message"` // Envelope containing the user turn prompt text sent to agy stdin.
}

// streamResult represents a decoded JSON event emitted on stdout by agy in stream-json mode.
type streamResult struct {
	Event          string `json:"event"`           // Stream event type (e.g., "init", "result").
	ConversationID string `json:"conversation_id"` // Top-level conversation ID emitted on init/result events.
	Result         struct {
		ConversationID string `json:"conversation_id"` // Optional nested conversation ID on result events.
		Status         string `json:"status"`          // Execution status (e.g., "OK" or "ERROR").
		Response       string `json:"response"`        // Model response text for the turn.
		Error          string `json:"error"`           // Error description when Status is "ERROR".
		Usage          struct {
			InputTokens     int `json:"input_tokens"`      // Cumulative input tokens consumed.
			OutputTokens    int `json:"output_tokens"`     // Cumulative output tokens generated.
			ThinkingTokens  int `json:"thinking_tokens"`   // Cumulative thinking tokens consumed.
			CacheReadTokens int `json:"cache_read_tokens"` // Cumulative cache-read tokens.
		} `json:"usage"` // Token usage metrics reported for the turn.
	} `json:"result"` // Nested result payload when Event is "result".
}

// extractAgyConversationIDs scans NDJSON stream-json stdout bytes and returns deduplicated
// conversation_id values emitted by agy (including partial output before timeout/error).
func extractAgyConversationIDs(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{})
	var ids []string
	decoder := json.NewDecoder(bytes.NewReader(raw))
	for decoder.More() {
		var msg streamResult
		if err := decoder.Decode(&msg); err != nil {
			break
		}
		for _, cand := range []string{msg.ConversationID, msg.Result.ConversationID} {
			cand = strings.TrimSpace(cand)
			if cand == "" {
				continue
			}
			if _, ok := seen[cand]; ok {
				continue
			}
			seen[cand] = struct{}{}
			ids = append(ids, cand)
		}
	}
	return ids
}

// resolveCLIBin returns the configured Antigravity CLI executable name or path.
// It checks ANTIGRAVITY_CLI_BIN first and defaults to "agy".
func resolveCLIBin() string {
	if bin := strings.TrimSpace(os.Getenv("ANTIGRAVITY_CLI_BIN")); bin != "" {
		return expandHome(bin)
	}
	return "agy"
}

// prepareAgyHomeAndEnv prepares the isolated agy HOME directory, stages the distiller agent,
// and returns (isolatedHome, env). isolatedHome is empty if preparation failed.
func (h *Housekeeper) prepareAgyHomeAndEnv() (string, []string) {
	isolatedHome, err := telemetry.PrepareIsolatedAgyHome(h.DataDir)
	if err == nil && isolatedHome != "" {
		agentPath := filepath.Join(isolatedHome, ".gemini", "config", "agents", "repo-memory-distiller", "agent.md")
		agentContent := []byte(packagingantigravity.GenerateDistillerAgentMD())
		if cur, readErr := os.ReadFile(agentPath); readErr != nil || !bytes.Equal(cur, agentContent) {
			if mkErr := os.MkdirAll(filepath.Dir(agentPath), 0o755); mkErr == nil {
				_ = os.WriteFile(agentPath, agentContent, 0o644)
			}
		}
		return isolatedHome, append(telemetry.IsolatedAgyEnv(os.Environ(), isolatedHome), "REPO_MEMORY_HOUSEKEEPING=1")
	}
	return "", append(os.Environ(), "REPO_MEMORY_HOUSEKEEPING=1", "REPO_MEMORY_INTERNAL=1")
}

// prepareAgyEnv builds an isolated environment for Housekeeper agy invocations
// with global MCP servers disabled and the repo-memory-distiller agent staged.
func (h *Housekeeper) prepareAgyEnv() []string {
	_, env := h.prepareAgyHomeAndEnv()
	return env
}

// isInvalidModelSelectionErr reports whether err indicates agy rejected a pinned --model or --effort.
func isInvalidModelSelectionErr(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "invalid model selection") ||
		strings.Contains(lower, "is not recognized as a known model")
}

// buildAgyArgs constructs common headless agy CLI flags for single-turn and multi-turn runs.
func (h *Housekeeper) buildAgyArgs(stage harness.Stage, prompt, projectArg, model, effort string, multiTurn bool) []string {
	args := []string{"-p", prompt}
	if multiTurn {
		args = append(args, "--input-format", "stream-json")
	}
	args = append(args,
		"--output-format", "stream-json",
		"--print-timeout", h.Timeout,
		"--project", projectArg,
		"--log-file", os.DevNull,
		"--dangerously-skip-permissions",
	)
	if strings.TrimSpace(model) != "" {
		args = append(args, "--model", strings.TrimSpace(model))
	}
	if strings.TrimSpace(effort) != "" {
		args = append(args, "--effort", strings.TrimSpace(effort))
	}
	if stage == harness.StageDistill || stage == harness.StageConsolidate {
		args = append(args, "--agent", "repo-memory-distiller")
	}
	return args
}

// Run executes a single pipeline stage via the agy CLI and returns its output payload and token usage.
// It returns harness.ErrQuotaExhausted (discoverable via errors.Is) if agy exits with code 3.
// If agy rejects an explicitly configured model/effort, Run warns and retries once using the harness default.
func (h *Housekeeper) Run(ctx context.Context, stage harness.Stage, input any) (harness.Result, error) {
	// --- Step 1: Prepare isolated working directory and format stage prompt ---
	workDir := filepath.Join(h.DataDir, "runs", h.RepoID)
	if err := os.MkdirAll(workDir, 0755); err != nil {
		return harness.Result{}, fmt.Errorf("failed to create work dir: %w", err)
	}

	projectArg := fmt.Sprintf("repo-memory-%s", h.RepoID)

	var prompt string
	if stage == harness.StageDistill || stage == harness.StageConsolidate {
		if s, ok := input.(string); ok {
			prompt = s
		} else {
			inputBytes, err := json.Marshal(input)
			if err != nil {
				return harness.Result{}, fmt.Errorf("failed to marshal input: %w", err)
			}
			prompt = string(inputBytes)
		}
	} else {
		inputBytes, err := json.Marshal(input)
		if err != nil {
			return harness.Result{}, fmt.Errorf("failed to marshal input: %w", err)
		}

		var schemaGuide string
		switch stage {
		case harness.StageReconcile:
			schemaGuide = "Return strictly JSON in the form:\n{\n  \"actions\": [\n    {\"op\": \"create|support|refine|contradict|supersede|promote|discard\", \"candidate\": ..., \"target_id\": \"clm-...\", \"rationale\": \"...\"}\n  ]\n}"
		case harness.StageVerify:
			schemaGuide = "Return strictly JSON in the form:\n{\n  \"consistent\": true,\n  \"rationale\": \"...\"\n}"
		case harness.StageTriage:
			schemaGuide = "Return strictly JSON in the form:\n{\n  \"decisions\": [\n    {\"id\": \"...\", \"keep\": true, \"reason\": \"...\"}\n  ]\n}"
		}

		prompt = fmt.Sprintf("You are executing the %s pipeline stage. DO NOT call any tools. %s\n\nInput:\n%s", stage, schemaGuide, string(inputBytes))
	}

	// --- Step 2: Execute with configured model/effort and auto-fallback if rejected ---
	h.mu.Lock()
	model := strings.TrimSpace(h.Model)
	effort := strings.TrimSpace(h.Effort)
	h.mu.Unlock()

	res, err := h.runOnce(ctx, stage, workDir, projectArg, prompt, model, effort)
	if err != nil && (model != "" || effort != "") && isInvalidModelSelectionErr(err) {
		fmt.Fprintf(os.Stderr, "warning: agy rejected model/effort (%q/%q); falling back to harness default: %v\n", model, effort, err)
		fallbackRes, fallbackErr := h.runOnce(ctx, stage, workDir, projectArg, prompt, "", "")
		if fallbackErr == nil {
			h.mu.Lock()
			h.Model = ""
			h.Effort = ""
			h.mu.Unlock()
		}
		return fallbackRes, fallbackErr
	}
	return res, err
}

// encodeStreamJSONPrompts encodes one or more prompts as NDJSON stream-json user events
// so agy receives arbitrarily large prompts via stdin instead of argv (avoiding ARG_MAX/E2BIG).
func encodeStreamJSONPrompts(prompts []string) ([]byte, error) {
	var buf bytes.Buffer
	for _, prompt := range prompts {
		var evt streamInputUserEvent
		evt.Event = "user"
		evt.Message.Content = prompt
		line, err := json.Marshal(evt)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal stream-json user event: %w", err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

func (h *Housekeeper) runOnce(ctx context.Context, stage harness.Stage, workDir, projectArg, prompt, model, effort string) (harness.Result, error) {
	stdinBytes, err := encodeStreamJSONPrompts([]string{prompt})
	if err != nil {
		return harness.Result{}, err
	}

	args := h.buildAgyArgs(stage, "", projectArg, model, effort, true)
	cmd := exec.CommandContext(ctx, resolveCLIBin(), args...)

	isolatedHome, env := h.prepareAgyHomeAndEnv()
	cmd.Env = env
	cmd.Dir = workDir
	cmd.Stdin = bytes.NewReader(stdinBytes)

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	defer func() {
		if isolatedHome == "" {
			return
		}
		for _, cid := range extractAgyConversationIDs(stdout.Bytes()) {
			telemetry.RemoveAgyConversation(isolatedHome, cid)
		}
	}()

	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 3 {
			return harness.Result{}, harness.ErrQuotaExhausted
		}
		return harness.Result{}, fmt.Errorf("agy execution failed: %v\nStderr: %s", err, stderr.String())
	}

	var result harness.Result
	decoder := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	for decoder.More() {
		var msg streamResult
		if err := decoder.Decode(&msg); err != nil {
			return result, fmt.Errorf("failed to decode stream-json: %w", err)
		}
		if msg.Event == "result" {
			if msg.Result.Status == "ERROR" {
				return result, fmt.Errorf("agy returned error: %s", msg.Result.Error)
			}
			payload := msg.Result.Response

			if stage != harness.StageDistill && stage != harness.StageConsolidate {
				first := strings.Index(payload, "{")
				last := strings.LastIndex(payload, "}")
				if first != -1 && last != -1 && last >= first {
					payload = payload[first : last+1]
				}
			}

			result.Payload = strings.TrimSpace(payload)
			result.Usage = harness.Usage{
				InputTokens:     msg.Result.Usage.InputTokens,
				OutputTokens:    msg.Result.Usage.OutputTokens,
				ThinkingTokens:  msg.Result.Usage.ThinkingTokens,
				CacheReadTokens: msg.Result.Usage.CacheReadTokens,
			}
		}
	}

	if result.Payload == "" {
		return result, fmt.Errorf("agy returned empty payload. Stdout: %s\nStderr: %s", stdout.String(), stderr.String())
	}
	return result, nil
}

// RunMultiTurn executes prompts sequentially in a single warm stream-json agy session
// and returns per-turn results with delta token usage.
// If the multi-turn agy process exits with code 3, RunMultiTurn returns harness.ErrQuotaExhausted.
// If agy rejects an explicitly configured model/effort, RunMultiTurn warns and retries once using the harness default.
func (h *Housekeeper) RunMultiTurn(ctx context.Context, stage harness.Stage, prompts []string) ([]harness.Result, error) {
	// --- Step 1: Validate prompts and encode stream-json user events into stdin buffer ---
	if len(prompts) == 0 {
		return nil, nil
	}

	workDir := filepath.Join(h.DataDir, "runs", h.RepoID)
	if err := os.MkdirAll(workDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create work dir: %w", err)
	}

	projectArg := fmt.Sprintf("repo-memory-%s", h.RepoID)

	stdinBytes, err := encodeStreamJSONPrompts(prompts)
	if err != nil {
		return nil, err
	}

	// --- Step 2: Execute with configured model/effort and auto-fallback if rejected ---
	h.mu.Lock()
	model := strings.TrimSpace(h.Model)
	effort := strings.TrimSpace(h.Effort)
	h.mu.Unlock()

	results, err := h.runMultiTurnOnce(ctx, stage, workDir, projectArg, stdinBytes, len(prompts), model, effort)
	if err != nil && (model != "" || effort != "") && isInvalidModelSelectionErr(err) {
		fmt.Fprintf(os.Stderr, "warning: agy rejected model/effort (%q/%q); falling back to harness default: %v\n", model, effort, err)
		fallbackRes, fallbackErr := h.runMultiTurnOnce(ctx, stage, workDir, projectArg, stdinBytes, len(prompts), "", "")
		if fallbackErr == nil {
			h.mu.Lock()
			h.Model = ""
			h.Effort = ""
			h.mu.Unlock()
		}
		return fallbackRes, fallbackErr
	}
	return results, err
}

func (h *Housekeeper) runMultiTurnOnce(ctx context.Context, stage harness.Stage, workDir, projectArg string, stdinBytes []byte, promptCount int, model, effort string) ([]harness.Result, error) {
	args := h.buildAgyArgs(stage, "", projectArg, model, effort, true)
	cmd := exec.CommandContext(ctx, resolveCLIBin(), args...)
	isolatedHome, env := h.prepareAgyHomeAndEnv()
	cmd.Env = env
	cmd.Dir = workDir
	cmd.Stdin = bytes.NewReader(stdinBytes)

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	defer func() {
		if isolatedHome == "" {
			return
		}
		for _, cid := range extractAgyConversationIDs(stdout.Bytes()) {
			telemetry.RemoveAgyConversation(isolatedHome, cid)
		}
	}()

	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 3 {
			return nil, harness.ErrQuotaExhausted
		}
		return nil, fmt.Errorf("agy multi-turn execution failed: %v\nStderr: %s", err, stderr.String())
	}

	var results []harness.Result
	var prevUsage harness.Usage

	decoder := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	for decoder.More() {
		var msg streamResult
		if err := decoder.Decode(&msg); err != nil {
			return results, fmt.Errorf("failed to decode stream-json: %w", err)
		}
		if msg.Event == "result" {
			if msg.Result.Status == "ERROR" {
				return results, fmt.Errorf("agy returned error: %s", msg.Result.Error)
			}

			payload := strings.TrimSpace(msg.Result.Response)
			cur := harness.Usage{
				InputTokens:     msg.Result.Usage.InputTokens,
				OutputTokens:    msg.Result.Usage.OutputTokens,
				ThinkingTokens:  msg.Result.Usage.ThinkingTokens,
				CacheReadTokens: msg.Result.Usage.CacheReadTokens,
			}

			turnUsage := cur
			if len(results) > 0 && cur.InputTokens >= prevUsage.InputTokens && cur.OutputTokens >= prevUsage.OutputTokens {
				turnUsage = harness.Usage{
					InputTokens:     cur.InputTokens - prevUsage.InputTokens,
					OutputTokens:    cur.OutputTokens - prevUsage.OutputTokens,
					ThinkingTokens:  max(0, cur.ThinkingTokens-prevUsage.ThinkingTokens),
					CacheReadTokens: max(0, cur.CacheReadTokens-prevUsage.CacheReadTokens),
				}
			}
			prevUsage = cur

			results = append(results, harness.Result{
				Payload: payload,
				Usage:   turnUsage,
			})
		}
	}

	if len(results) != promptCount {
		return results, fmt.Errorf("agy multi-turn returned %d results for %d prompts. Stdout: %s\nStderr: %s", len(results), promptCount, stdout.String(), stderr.String())
	}

	return results, nil
}


