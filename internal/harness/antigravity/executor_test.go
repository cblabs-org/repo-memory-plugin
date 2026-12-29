/*
 * repo-memory-plugin (c) 2026 cblabs-org
 * https://github.com/cblabs-org/repo-memory-plugin
 * SPDX-License-Identifier: Apache-2.0
 */

package antigravity_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/cblabs-org/repo-memory-plugin/internal/harness"
	"github.com/cblabs-org/repo-memory-plugin/internal/harness/antigravity"
)

func TestHousekeeperRun_StageDistill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script mock not supported on windows")
	}

	tmpDir := t.TempDir()
	binDir := filepath.Join(tmpDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatal(err)
	}

	capturedArgsFile := filepath.Join(tmpDir, "args.txt")
	capturedEnvFile := filepath.Join(tmpDir, "env.txt")
	capturedStdinFile := filepath.Join(tmpDir, "stdin.txt")

	fakeAgy := filepath.Join(binDir, "agy")
	script := `#!/bin/sh
printf "%s\n" "$@" > "` + capturedArgsFile + `"
printf "HK=%s\nINT=%s\n" "$REPO_MEMORY_HOUSEKEEPING" "$REPO_MEMORY_INTERNAL" > "` + capturedEnvFile + `"
cat > "` + capturedStdinFile + `"
cat << 'EOF'
{"event":"result","result":{"status":"SUCCESS","response":"` + "```repo-memory-note\\n- type: gotcha\\n  title: Keep curly braces in {code}\\n  why: Reason\\n  do: Action\\n  anchors: [a.go]\\n  step_citations: [1]\\n```\\necho_token: abcdef0123456789" + `","usage":{"input_tokens":120,"output_tokens":45}}}
EOF
`
	if err := os.WriteFile(fakeAgy, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	hk := antigravity.NewHousekeeper(tmpDir, "repo-1", "flash", "1m")
	inputContainer := "<session-log-abcdef0123456789>\n{\"i\":1,\"actor\":\"user\",\"kind\":\"user\",\"text\":\"hi\"}\n</session-log-abcdef0123456789>"
	res, err := hk.Run(context.Background(), harness.StageDistill, inputContainer)
	if err != nil {
		t.Fatalf("hk.Run(StageDistill) failed: %v", err)
	}

	if !strings.Contains(res.Payload, "```repo-memory-note") || !strings.Contains(res.Payload, "echo_token: abcdef0123456789") {
		t.Errorf("expected full YAML + echo_token preserved in Payload, got:\n%s", res.Payload)
	}
	if res.Usage.InputTokens != 120 || res.Usage.OutputTokens != 45 {
		t.Errorf("unexpected usage: %+v", res.Usage)
	}

	argsBytes, err := os.ReadFile(capturedArgsFile)
	if err != nil {
		t.Fatal(err)
	}
	argsStr := string(argsBytes)
	for _, wantArg := range []string{
		"--input-format\nstream-json",
		"--output-format\nstream-json",
		"--agent\nrepo-memory-distiller",
	} {
		if !strings.Contains(argsStr, wantArg) {
			t.Errorf("expected %q in args, got:\n%s", wantArg, argsStr)
		}
	}
	if strings.Contains(argsStr, "<session-log-abcdef0123456789>") {
		t.Errorf("expected session-log prompt delivered over stdin rather than argv, got:\n%s", argsStr)
	}

	stdinBytes, err := os.ReadFile(capturedStdinFile)
	if err != nil {
		t.Fatal(err)
	}
	stdinStr := string(stdinBytes)
	if !strings.Contains(stdinStr, `"event":"user"`) || !strings.Contains(stdinStr, "session-log-abcdef0123456789") {
		t.Errorf("expected stream-json user event with session-log payload on stdin, got:\n%s", stdinStr)
	}

	envBytes, err := os.ReadFile(capturedEnvFile)
	if err != nil {
		t.Fatal(err)
	}
	envStr := string(envBytes)
	if !strings.Contains(envStr, "HK=1") || !strings.Contains(envStr, "INT=1") {
		t.Errorf("expected REPO_MEMORY_HOUSEKEEPING=1 and REPO_MEMORY_INTERNAL=1, got:\n%s", envStr)
	}
}

func TestHousekeeperRunMultiTurn_StageConsolidate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script mock not supported on windows")
	}

	tmpDir := t.TempDir()
	binDir := filepath.Join(tmpDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatal(err)
	}

	capturedArgsFile := filepath.Join(tmpDir, "args.txt")
	capturedStdinFile := filepath.Join(tmpDir, "stdin.txt")

	fakeAgy := filepath.Join(binDir, "agy")
	script := `#!/bin/sh
printf "%s\n" "$@" > "` + capturedArgsFile + `"
cat > "` + capturedStdinFile + `"
cat << 'EOF'
{"event":"result","result":{"status":"SUCCESS","response":"{\"ops\":[],\"echo_token\":\"tok1\"}","usage":{"input_tokens":1000,"output_tokens":50,"thinking_tokens":10,"cache_read_tokens":0}}}
{"event":"result","result":{"status":"SUCCESS","response":"{\"ops\":[],\"echo_token\":\"tok2\"}","usage":{"input_tokens":1300,"output_tokens":90,"thinking_tokens":25,"cache_read_tokens":900}}}
EOF
`
	if err := os.WriteFile(fakeAgy, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	hk := antigravity.NewHousekeeper(tmpDir, "repo-1", "flash", "1m")
	prompts := []string{
		"<consolidation-batch-tok1>\n{\"scope\":\"mod/a\"}\n</consolidation-batch-tok1>",
		"<consolidation-batch-tok2>\n{\"scope\":\"mod/b\"}\n</consolidation-batch-tok2>",
	}

	results, err := hk.RunMultiTurn(context.Background(), harness.StageConsolidate, prompts)
	if err != nil {
		t.Fatalf("hk.RunMultiTurn(StageConsolidate) failed: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}

	if results[0].Payload != `{"ops":[],"echo_token":"tok1"}` {
		t.Errorf("unexpected turn 0 payload: %s", results[0].Payload)
	}
	if results[0].Usage.InputTokens != 1000 || results[0].Usage.OutputTokens != 50 || results[0].Usage.ThinkingTokens != 10 {
		t.Errorf("unexpected turn 0 usage: %+v", results[0].Usage)
	}

	if results[1].Payload != `{"ops":[],"echo_token":"tok2"}` {
		t.Errorf("unexpected turn 1 payload: %s", results[1].Payload)
	}
	// Cumulative delta check: 1300 - 1000 = 300 input, 90 - 50 = 40 output, 25 - 10 = 15 thinking, 900 - 0 = 900 cache read
	if results[1].Usage.InputTokens != 300 || results[1].Usage.OutputTokens != 40 || results[1].Usage.ThinkingTokens != 15 || results[1].Usage.CacheReadTokens != 900 {
		t.Errorf("unexpected turn 1 delta usage: %+v", results[1].Usage)
	}

	argsBytes, err := os.ReadFile(capturedArgsFile)
	if err != nil {
		t.Fatal(err)
	}
	argsStr := string(argsBytes)
	for _, wantArg := range []string{
		"--input-format\nstream-json",
		"--output-format\nstream-json",
		"--agent\nrepo-memory-distiller",
	} {
		if !strings.Contains(argsStr, wantArg) {
			t.Errorf("expected %q in args, got:\n%s", wantArg, argsStr)
		}
	}

	stdinBytes, err := os.ReadFile(capturedStdinFile)
	if err != nil {
		t.Fatal(err)
	}
	stdinLines := strings.Split(strings.TrimSpace(string(stdinBytes)), "\n")
	if len(stdinLines) != 2 {
		t.Fatalf("expected 2 NDJSON lines on stdin, got %d:\n%s", len(stdinLines), string(stdinBytes))
	}
	for i, line := range stdinLines {
		if !strings.Contains(line, `"event":"user"`) || !strings.Contains(line, `"message":{"content":`) {
			t.Errorf("stdin line %d missing stream-json user event shape: %s", i, line)
		}
	}
}

func TestHousekeeperRun_IsolatedHomeEmptyModelAndLogSuppression(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script mock not supported on windows")
	}

	tmpDir := t.TempDir()
	binDir := filepath.Join(tmpDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatal(err)
	}

	capturedArgsFile := filepath.Join(tmpDir, "args.txt")
	capturedEnvFile := filepath.Join(tmpDir, "env.txt")

	fakeAgy := filepath.Join(binDir, "agy")
	script := `#!/bin/sh
printf "%s\n" "$@" > "` + capturedArgsFile + `"
printf "HOME=%s\nHK=%s\nINT=%s\nGEMINI_DIR=%s\n" "$HOME" "$REPO_MEMORY_HOUSEKEEPING" "$REPO_MEMORY_INTERNAL" "$ANTIGRAVITY_GEMINI_DIR" > "` + capturedEnvFile + `"
cat >/dev/null
cat << 'EOF'
{"event":"result","result":{"status":"SUCCESS","response":"NONE\necho_token: abc","usage":{"input_tokens":10,"output_tokens":2}}}
EOF
`
	if err := os.WriteFile(fakeAgy, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ANTIGRAVITY_GEMINI_DIR", "/should/be/stripped")
	t.Setenv("REPO_MEMORY_HOUSEKEEPING_MODEL", "")

	hk := antigravity.NewHousekeeper(tmpDir, "repo-1", "", "1m")
	if hk.Model != "" {
		t.Fatalf("expected empty default Model so --model is omitted, got %q", hk.Model)
	}

	res, err := hk.Run(context.Background(), harness.StageDistill, "<session-log-abc>\n</session-log-abc>")
	if err != nil {
		t.Fatalf("hk.Run failed: %v", err)
	}
	if !strings.Contains(res.Payload, "NONE") {
		t.Fatalf("unexpected payload: %q", res.Payload)
	}

	argsBytes, err := os.ReadFile(capturedArgsFile)
	if err != nil {
		t.Fatal(err)
	}
	argsStr := string(argsBytes)
	if strings.Contains(argsStr, "--model\n") {
		t.Errorf("expected --model omitted when Model is empty, got:\n%s", argsStr)
	}
	if !strings.Contains(argsStr, "--log-file\n"+os.DevNull) {
		t.Errorf("expected --log-file %s in args, got:\n%s", os.DevNull, argsStr)
	}

	envBytes, err := os.ReadFile(capturedEnvFile)
	if err != nil {
		t.Fatal(err)
	}
	envStr := string(envBytes)
	expectedHome := filepath.Join(tmpDir, "agy-home")
	if !strings.Contains(envStr, "HOME="+expectedHome+"\n") {
		t.Errorf("expected isolated HOME=%s, got:\n%s", expectedHome, envStr)
	}
	if !strings.Contains(envStr, "HK=1\n") || !strings.Contains(envStr, "INT=1\n") {
		t.Errorf("expected HK=1 and INT=1, got:\n%s", envStr)
	}
	if !strings.Contains(envStr, "GEMINI_DIR=\n") {
		t.Errorf("expected ANTIGRAVITY_GEMINI_DIR stripped, got:\n%s", envStr)
	}

	mcpCfg, err := os.ReadFile(filepath.Join(expectedHome, ".gemini", "config", "mcp_config.json"))
	if err != nil {
		t.Fatalf("expected staged mcp_config.json: %v", err)
	}
	if strings.TrimSpace(string(mcpCfg)) != `{"mcpServers":{}}` {
		t.Errorf("unexpected mcp_config.json: %s", string(mcpCfg))
	}
	agentMD, err := os.ReadFile(filepath.Join(expectedHome, ".gemini", "config", "agents", "repo-memory-distiller", "agent.md"))
	if err != nil {
		t.Fatalf("expected staged distiller agent.md: %v", err)
	}
	if !strings.Contains(string(agentMD), "name: repo-memory-distiller") {
		t.Errorf("unexpected agent.md contents:\n%s", string(agentMD))
	}
}

func TestHousekeeper_ConfigAndEffortResolution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script mock not supported on windows")
	}

	t.Run("reads model and effort from config.yaml and allows env override", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfgYAML := "enabled: true\nhousekeeping_model: gemini-4-neon-low\nhousekeeping_effort: medium\n"
		if err := os.WriteFile(filepath.Join(tmpDir, "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
			t.Fatal(err)
		}

		t.Setenv("REPO_MEMORY_HOUSEKEEPING_MODEL", "")
		t.Setenv("REPO_MEMORY_HOUSEKEEPING_EFFORT", "")
		hk := antigravity.NewHousekeeper(tmpDir, "repo-1", "", "1m")
		if hk.Model != "gemini-4-neon-low" {
			t.Errorf("Model = %q, want gemini-4-neon-low", hk.Model)
		}
		if hk.Effort != "medium" {
			t.Errorf("Effort = %q, want medium", hk.Effort)
		}

		t.Setenv("REPO_MEMORY_HOUSEKEEPING_MODEL", "gemini-4-carbon-low")
		t.Setenv("REPO_MEMORY_HOUSEKEEPING_EFFORT", "none")
		hk2 := antigravity.NewHousekeeper(tmpDir, "repo-1", "", "1m")
		if hk2.Model != "gemini-4-carbon-low" {
			t.Errorf("env Model = %q, want gemini-4-carbon-low", hk2.Model)
		}
		if hk2.Effort != "" {
			t.Errorf("env Effort=none should normalize to empty, got %q", hk2.Effort)
		}
	})

	t.Run("defaults to --effort low when unset and omits --effort when none", func(t *testing.T) {
		tmpDir := t.TempDir()
		binDir := filepath.Join(tmpDir, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		capturedArgsFile := filepath.Join(tmpDir, "args.txt")
		fakeAgy := filepath.Join(binDir, "agy")
		script := `#!/bin/sh
printf "%s\n" "$@" > "` + capturedArgsFile + `"
cat >/dev/null
cat << 'EOF'
{"event":"result","result":{"status":"SUCCESS","response":"NONE\necho_token: abc","usage":{"input_tokens":10,"output_tokens":2}}}
EOF
`
		if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("REPO_MEMORY_HOUSEKEEPING_MODEL", "")
		t.Setenv("REPO_MEMORY_HOUSEKEEPING_EFFORT", "")

		hk := antigravity.NewHousekeeper(tmpDir, "repo-1", "", "1m")
		if _, err := hk.Run(context.Background(), harness.StageDistill, "prompt"); err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		argsBytes, _ := os.ReadFile(capturedArgsFile)
		if !strings.Contains(string(argsBytes), "--effort\nlow\n") {
			t.Errorf("expected default --effort low, got:\n%s", string(argsBytes))
		}

		t.Setenv("REPO_MEMORY_HOUSEKEEPING_EFFORT", "none")
		hkNoEffort := antigravity.NewHousekeeper(tmpDir, "repo-1", "", "1m")
		if _, err := hkNoEffort.Run(context.Background(), harness.StageDistill, "prompt"); err != nil {
			t.Fatalf("Run without effort failed: %v", err)
		}
		argsBytes2, _ := os.ReadFile(capturedArgsFile)
		if strings.Contains(string(argsBytes2), "--effort\n") {
			t.Errorf("expected --effort omitted when set to none, got:\n%s", string(argsBytes2))
		}
	})
}

func TestHousekeeper_StaleModelAutoFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script mock not supported on windows")
	}

	t.Run("Run retries without --model and latches fallback on invalid model selection", func(t *testing.T) {
		tmpDir := t.TempDir()
		binDir := filepath.Join(tmpDir, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		invocationsFile := filepath.Join(tmpDir, "invocations.log")
		fakeAgy := filepath.Join(binDir, "agy")
		script := `#!/bin/sh
echo "CALL:$*" >> "` + invocationsFile + `"
cat >/dev/null
for arg in "$@"; do
  if [ "$arg" = "retired-model" ]; then
    echo 'error: invalid model selection (--model "retired-model"): model retired-model is not recognized as a known model' >&2
    exit 1
  fi
done
cat << 'EOF'
{"event":"result","result":{"status":"SUCCESS","response":"NONE\necho_token: ok","usage":{"input_tokens":12,"output_tokens":3}}}
EOF
`
		if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		hk := antigravity.NewHousekeeper(tmpDir, "repo-1", "retired-model", "1m")
		res, err := hk.Run(context.Background(), harness.StageDistill, "prompt-1")
		if err != nil {
			t.Fatalf("expected auto-fallback to succeed, got: %v", err)
		}
		if !strings.Contains(res.Payload, "NONE") {
			t.Errorf("unexpected payload: %q", res.Payload)
		}
		if hk.Model != "" || hk.Effort != "" {
			t.Errorf("expected fallback to latch Model/Effort empty, got Model=%q Effort=%q", hk.Model, hk.Effort)
		}

		// Second call should go straight to default without hitting retired-model again.
		if _, err := hk.Run(context.Background(), harness.StageDistill, "prompt-2"); err != nil {
			t.Fatalf("second Run failed: %v", err)
		}

		invBytes, _ := os.ReadFile(invocationsFile)
		lines := strings.Split(strings.TrimSpace(string(invBytes)), "\n")
		if len(lines) != 3 {
			t.Fatalf("expected 3 agy invocations (fail + fallback + cached direct), got %d:\n%s", len(lines), string(invBytes))
		}
		if !strings.Contains(lines[0], "--model retired-model") {
			t.Errorf("expected first call to try retired-model, got: %s", lines[0])
		}
		if strings.Contains(lines[1], "--model") || strings.Contains(lines[2], "--model") {
			t.Errorf("expected fallback calls to omit --model, got:\n%s\n%s", lines[1], lines[2])
		}
	})

	t.Run("RunMultiTurn retries without --model on invalid model selection", func(t *testing.T) {
		tmpDir := t.TempDir()
		binDir := filepath.Join(tmpDir, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		invocationsFile := filepath.Join(tmpDir, "mt-invocations.log")
		fakeAgy := filepath.Join(binDir, "agy")
		script := `#!/bin/sh
echo "CALL:$*" >> "` + invocationsFile + `"
cat >/dev/null
for arg in "$@"; do
  if [ "$arg" = "retired-model" ]; then
    echo '{"event":"result","result":{"status":"ERROR","error":"invalid model selection: model retired-model is not recognized as a known model"}}'
    exit 0
  fi
done
cat << 'EOF'
{"event":"result","result":{"status":"SUCCESS","response":"{\"ops\":[],\"echo_token\":\"t1\"}","usage":{"input_tokens":10,"output_tokens":2}}}
EOF
`
		if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		hk := antigravity.NewHousekeeper(tmpDir, "repo-1", "retired-model", "1m")
		results, err := hk.RunMultiTurn(context.Background(), harness.StageConsolidate, []string{"batch-1"})
		if err != nil {
			t.Fatalf("expected RunMultiTurn auto-fallback to succeed, got: %v", err)
		}
		if len(results) != 1 || !strings.Contains(results[0].Payload, "t1") {
			t.Fatalf("unexpected RunMultiTurn results: %+v", results)
		}

		invBytes, _ := os.ReadFile(invocationsFile)
		lines := strings.Split(strings.TrimSpace(string(invBytes)), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 agy invocations (fail + fallback), got %d:\n%s", len(lines), string(invBytes))
		}
		if strings.Contains(lines[1], "--model") {
			t.Errorf("expected fallback call to omit --model, got: %s", lines[1])
		}
	})
}

func TestHousekeeperRun_LargePromptViaStdinAvoidsArgMax(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script mock not supported on windows")
	}

	tmpDir := t.TempDir()
	binDir := filepath.Join(tmpDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatal(err)
	}

	capturedArgsFile := filepath.Join(tmpDir, "args.txt")
	capturedStdinFile := filepath.Join(tmpDir, "stdin.txt")

	fakeAgy := filepath.Join(binDir, "agy")
	script := `#!/bin/sh
printf "%s\n" "$@" > "` + capturedArgsFile + `"
cat > "` + capturedStdinFile + `"
cat << 'EOF'
{"event":"result","result":{"status":"SUCCESS","response":"NONE\necho_token: big","usage":{"input_tokens":10000,"output_tokens":5}}}
EOF
`
	if err := os.WriteFile(fakeAgy, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// >512 KB exceeds typical OS ARG_MAX limits when passed in argv, proving stdin avoids E2BIG.
	hugePrompt := "<session-log-big>\n" + strings.Repeat("A", 600*1024) + "\n</session-log-big>"
	hk := antigravity.NewHousekeeper(tmpDir, "repo-1", "", "1m")
	res, err := hk.Run(context.Background(), harness.StageDistill, hugePrompt)
	if err != nil {
		t.Fatalf("hk.Run with >512KB prompt failed: %v", err)
	}
	if !strings.Contains(res.Payload, "NONE") {
		t.Errorf("unexpected payload: %q", res.Payload)
	}

	argsInfo, err := os.Stat(capturedArgsFile)
	if err != nil {
		t.Fatal(err)
	}
	if argsInfo.Size() > 1024 {
		t.Errorf("expected argv size to stay tiny (<1KB), got %d bytes", argsInfo.Size())
	}

	stdinInfo, err := os.Stat(capturedStdinFile)
	if err != nil {
		t.Fatal(err)
	}
	if stdinInfo.Size() < 600*1024 {
		t.Errorf("expected full >600KB payload on stdin, got %d bytes", stdinInfo.Size())
	}
}

func TestHousekeeperRun_CleansUpAgyConversationOnSuccessAndError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script mock not supported on windows")
	}

	t.Run("success removes own conv and preserves sibling", func(t *testing.T) {
		tmpDir := t.TempDir()
		binDir := filepath.Join(tmpDir, "bin")
		_ = os.MkdirAll(binDir, 0o755)
		cliDir := filepath.Join(tmpDir, "agy-home", ".gemini", "antigravity-cli")
		_ = os.MkdirAll(filepath.Join(cliDir, "conversations"), 0o755)
		_ = os.MkdirAll(filepath.Join(cliDir, "brain", "conv-sibling"), 0o755)
		_ = os.MkdirAll(filepath.Join(cliDir, "presence"), 0o755)
		_ = os.WriteFile(filepath.Join(cliDir, "conversations", "conv-sibling.db"), []byte("keep"), 0o644)
		_ = os.WriteFile(filepath.Join(cliDir, "presence", "conv-sibling.lock"), nil, 0o644)

		fakeAgy := filepath.Join(binDir, "agy")
		script := `#!/bin/sh
cat >/dev/null
CLI="$HOME/.gemini/antigravity-cli"
mkdir -p "$CLI/conversations" "$CLI/brain/conv-done" "$CLI/presence"
echo db > "$CLI/conversations/conv-done.db"
echo wal > "$CLI/conversations/conv-done.db-wal"
echo tr > "$CLI/brain/conv-done/transcript.jsonl"
touch "$CLI/presence/conv-done.lock"
echo '{"event":"init","conversation_id":"conv-done"}'
echo '{"event":"result","result":{"status":"SUCCESS","response":"NONE","usage":{"input_tokens":5,"output_tokens":1}}}'
`
		if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		hk := antigravity.NewHousekeeper(tmpDir, "repo-1", "", "1m")
		if _, err := hk.Run(context.Background(), harness.StageDistill, "prompt"); err != nil {
			t.Fatalf("hk.Run failed: %v", err)
		}

		for _, gone := range []string{
			filepath.Join(cliDir, "conversations", "conv-done.db"),
			filepath.Join(cliDir, "conversations", "conv-done.db-wal"),
			filepath.Join(cliDir, "brain", "conv-done"),
			filepath.Join(cliDir, "presence", "conv-done.lock"),
		} {
			if _, err := os.Stat(gone); !os.IsNotExist(err) {
				t.Errorf("expected %s cleaned up, err=%v", gone, err)
			}
		}
		if _, err := os.Stat(filepath.Join(cliDir, "conversations", "conv-sibling.db")); err != nil {
			t.Errorf("expected sibling db preserved, err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(tmpDir, "agy-home", ".gemini", "config", "mcp_config.json")); err != nil {
			t.Errorf("expected mcp_config.json preserved, err=%v", err)
		}
	})

	t.Run("exit code 3 still cleans up conv", func(t *testing.T) {
		tmpDir := t.TempDir()
		binDir := filepath.Join(tmpDir, "bin")
		_ = os.MkdirAll(binDir, 0o755)
		cliDir := filepath.Join(tmpDir, "agy-home", ".gemini", "antigravity-cli")

		fakeAgy := filepath.Join(binDir, "agy")
		script := `#!/bin/sh
cat >/dev/null
CLI="$HOME/.gemini/antigravity-cli"
mkdir -p "$CLI/conversations" "$CLI/brain/conv-err" "$CLI/presence"
echo db > "$CLI/conversations/conv-err.db"
echo wal > "$CLI/conversations/conv-err.db-wal"
touch "$CLI/presence/conv-err.lock"
echo '{"event":"init","conversation_id":"conv-err"}'
exit 3
`
		if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		hk := antigravity.NewHousekeeper(tmpDir, "repo-1", "", "1m")
		_, err := hk.Run(context.Background(), harness.StageDistill, "prompt")
		if err == nil {
			t.Fatalf("expected error on exit 3")
		}
		for _, gone := range []string{
			filepath.Join(cliDir, "conversations", "conv-err.db"),
			filepath.Join(cliDir, "conversations", "conv-err.db-wal"),
			filepath.Join(cliDir, "brain", "conv-err"),
			filepath.Join(cliDir, "presence", "conv-err.lock"),
		} {
			if _, err := os.Stat(gone); !os.IsNotExist(err) {
				t.Errorf("expected %s cleaned up after error, err=%v", gone, err)
			}
		}
	})
}

func TestHousekeeperRunMultiTurn_CleansUpAgyConversation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script mock not supported on windows")
	}

	tmpDir := t.TempDir()
	binDir := filepath.Join(tmpDir, "bin")
	_ = os.MkdirAll(binDir, 0o755)
	cliDir := filepath.Join(tmpDir, "agy-home", ".gemini", "antigravity-cli")

	fakeAgy := filepath.Join(binDir, "agy")
	script := `#!/bin/sh
cat >/dev/null
CLI="$HOME/.gemini/antigravity-cli"
mkdir -p "$CLI/conversations" "$CLI/brain/conv-mt" "$CLI/presence"
echo db > "$CLI/conversations/conv-mt.db"
echo wal > "$CLI/conversations/conv-mt.db-wal"
touch "$CLI/presence/conv-mt.lock"
echo '{"event":"init","conversation_id":"conv-mt"}'
echo '{"event":"result","result":{"status":"SUCCESS","response":"{\"ops\":[]}","usage":{"input_tokens":10,"output_tokens":2}}}'
`
	if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	hk := antigravity.NewHousekeeper(tmpDir, "repo-1", "", "1m")
	if _, err := hk.RunMultiTurn(context.Background(), harness.StageConsolidate, []string{"b1"}); err != nil {
		t.Fatalf("RunMultiTurn failed: %v", err)
	}
	for _, gone := range []string{
		filepath.Join(cliDir, "conversations", "conv-mt.db"),
		filepath.Join(cliDir, "conversations", "conv-mt.db-wal"),
		filepath.Join(cliDir, "brain", "conv-mt"),
		filepath.Join(cliDir, "presence", "conv-mt.lock"),
	} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("expected %s cleaned up, err=%v", gone, err)
		}
	}
}

