/*
 * repo-memory-plugin (c) 2026 cblabs-org
 * https://github.com/cblabs-org/repo-memory-plugin
 * SPDX-License-Identifier: Apache-2.0
 */

package telemetry_test

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cblabs-org/repo-memory-plugin/internal/core/telemetry"
)

func TestCheckQuota_AgyNotInPATH(t *testing.T) {
	restore := telemetry.SetLookPathForTesting(func(file string) (string, error) {
		return "", exec.ErrNotFound
	})
	defer restore()

	ctx := context.Background()
	status, err := telemetry.CheckQuota(ctx)
	if err == nil {
		t.Fatalf("expected error when agy not in PATH, got nil (status: %+v)", status)
	}

	if !strings.Contains(err.Error(), "agy not found in PATH") {
		t.Errorf("expected 'agy not found in PATH' in error, got %v", err)
	}
}

func TestParseQuotaOutput_Valid(t *testing.T) {
	rawJSON := `{
  "conversation_id": "",
  "status": "SUCCESS",
  "response": "All Models\tGemini 3.8 Flash (High)\t60%\t2026-10-04T17:52:28Z\n",
  "duration_seconds": 0,
  "num_turns": 0,
  "usage": {
    "input_tokens": 0,
    "output_tokens": 0,
    "thinking_tokens": 0,
    "cache_read_tokens": 0,
    "total_tokens": 0
  },
  "command": {
    "name": "usage",
    "data": {
      "description": "View your available model quota.",
      "groups": [
        {
          "name": "All Models",
          "description": "Quota pools",
          "buckets": [
            {
              "id": "gemini-3.8-flash-high",
              "name": "Gemini 3.8 Flash (High)",
              "description": "Quota resets in 4 hours, 8 minutes.",
              "remaining_fraction": 0.602,
              "reset_time": "2026-10-04T17:52:28Z"
            },
            {
              "id": "gemini-pro-agent",
              "name": "Gemini 3.1 Pro (High)",
              "description": "Quota resets in 5 hours.",
              "remaining_fraction": 1.0,
              "reset_time": "2026-10-04T18:43:28Z"
            }
          ]
        }
      ]
    }
  }
}`

	qs, err := telemetry.ParseQuotaOutput([]byte(rawJSON))
	if err != nil {
		t.Fatalf("ParseQuotaOutput failed: %v", err)
	}

	if qs.Status != "SUCCESS" {
		t.Errorf("status: got %s, want SUCCESS", qs.Status)
	}
	if len(qs.Groups) != 1 {
		t.Fatalf("expected 1 group, got %d", len(qs.Groups))
	}
	if len(qs.Buckets) != 2 {
		t.Fatalf("expected 2 flattened buckets, got %d", len(qs.Buckets))
	}

	b, ok := qs.GetBucket("gemini-3.8-flash-high")
	if !ok {
		t.Fatal("expected bucket gemini-3.8-flash-high to be found")
	}
	if b.Name != "Gemini 3.8 Flash (High)" {
		t.Errorf("bucket name: got %s, want Gemini 3.8 Flash (High)", b.Name)
	}
	if b.RemainingFraction != 0.602 {
		t.Errorf("bucket fraction: got %f, want 0.602", b.RemainingFraction)
	}
	if b.ResetTime == nil {
		t.Fatal("expected non-nil ResetTime")
	}
	expectedTime, _ := time.Parse(time.RFC3339, "2026-10-04T17:52:28Z")
	if !b.ResetTime.Equal(expectedTime) {
		t.Errorf("reset time: got %v, want %v", b.ResetTime, expectedTime)
	}

	frac, ok := qs.RemainingFraction("gemini-pro-agent")
	if !ok || frac != 1.0 {
		t.Errorf("RemainingFraction: got %f, ok=%v, want 1.0, true", frac, ok)
	}

	_, ok = qs.RemainingFraction("non-existent")
	if ok {
		t.Error("expected non-existent bucket to return false")
	}
}

func TestParseQuotaOutput_NonSuccess(t *testing.T) {
	rawJSON := `{
  "status": "ERROR",
  "response": "Authentication failed"
}`

	_, err := telemetry.ParseQuotaOutput([]byte(rawJSON))
	if err == nil {
		t.Fatal("expected error for non-success status, got nil")
	}
	if !strings.Contains(err.Error(), "Authentication failed") {
		t.Errorf("expected error message to contain reason, got %v", err)
	}
}

func TestParseQuotaOutput_Malformed(t *testing.T) {
	_, err := telemetry.ParseQuotaOutput([]byte("not-json"))
	if err == nil {
		t.Fatal("expected error for malformed json, got nil")
	}
}

func TestCheckQuota_LiveIfAgyPresent(t *testing.T) {
	// If agy is actually present in PATH on the host running the test,
	// verify that CheckQuota runs cleanly without error.
	if _, err := exec.LookPath("agy"); err != nil {
		t.Skip("agy not in PATH, skipping live execution test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	qs, err := telemetry.CheckQuota(ctx)
	if err != nil {
		// agy might fail if no auth, but if it runs, let's log
		t.Logf("live CheckQuota returned: %v", err)
		return
	}

	if qs.Status != "SUCCESS" {
		t.Errorf("unexpected status: %s", qs.Status)
	}
	t.Logf("live CheckQuota found %d buckets in %d groups", len(qs.Buckets), len(qs.Groups))
}

func TestQuotaHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_QUOTA_HELPER") != "1" {
		return
	}
	if os.Getenv("GO_QUOTA_HELPER_FAIL") == "1" {
		fmt.Fprintln(os.Stderr, "simulated failure")
		os.Exit(1)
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
	passedArgs := args[sep+1:]
	if outFile := os.Getenv("GO_QUOTA_CAPTURE_FILE"); outFile != "" {
		wd, _ := os.Getwd()
		stdinBytes, _ := io.ReadAll(os.Stdin)
		record := fmt.Sprintf("ARGS=%s\nHOME=%s\nWD=%s\nGEMINI_DIR=%s\nINTERNAL=%s\nSTDIN_LEN=%d\n",
			strings.Join(passedArgs, "|"),
			os.Getenv("HOME"),
			wd,
			os.Getenv("ANTIGRAVITY_GEMINI_DIR"),
			os.Getenv("REPO_MEMORY_INTERNAL"),
			len(stdinBytes),
		)
		_ = os.WriteFile(outFile, []byte(record), 0o644)
	}

	fmt.Print(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","name":"Five Hour Limit Remaining","remaining_fraction":0.88}]}]}}}`)
	os.Exit(0)
}

func TestCheckQuota_IsolatedHomeAndLogSuppression(t *testing.T) {
	dataDir := t.TempDir()
	captureFile := filepath.Join(t.TempDir(), "capture.txt")

	t.Setenv("REPO_MEMORY_DATA_DIR", dataDir)
	t.Setenv("ANTIGRAVITY_GEMINI_DIR", "/should/be/stripped")
	t.Setenv("GO_WANT_QUOTA_HELPER", "1")
	t.Setenv("GO_QUOTA_CAPTURE_FILE", captureFile)

	restoreLook := telemetry.SetLookPathForTesting(func(file string) (string, error) {
		return "/fake/agy", nil
	})
	defer restoreLook()

	restoreExec := telemetry.SetExecCommandForTesting(func(ctx context.Context, name string, args ...string) *exec.Cmd {
		helperArgs := append([]string{"-test.run=TestQuotaHelperProcess", "--", name}, args...)
		return exec.CommandContext(ctx, os.Args[0], helperArgs...)
	})
	defer restoreExec()

	qs, err := telemetry.CheckQuota(context.Background())
	if err != nil {
		t.Fatalf("CheckQuota failed: %v", err)
	}
	if frac, ok := qs.RemainingFraction("gemini-5h"); !ok || frac != 0.88 {
		t.Fatalf("unexpected quota fraction: %v, ok=%v", frac, ok)
	}

	captured, err := os.ReadFile(captureFile)
	if err != nil {
		t.Fatalf("reading capture file: %v", err)
	}
	got := string(captured)
	expectedHome := filepath.Join(dataDir, "agy-home")

	if !strings.Contains(got, "--log-file|"+os.DevNull) {
		t.Errorf("expected --log-file %s in args, got:\n%s", os.DevNull, got)
	}
	if !strings.Contains(got, "--print-timeout|"+telemetry.DefaultQuotaCommandTimeout.String()) {
		t.Errorf("expected --print-timeout %s in args, got:\n%s", telemetry.DefaultQuotaCommandTimeout, got)
	}
	if !strings.Contains(got, "|-p|/usage|--output-format|json") {
		t.Errorf("expected -p /usage --output-format json in args, got:\n%s", got)
	}
	if !strings.Contains(got, "HOME="+expectedHome+"\n") {
		t.Errorf("expected isolated HOME=%s, got:\n%s", expectedHome, got)
	}
	if !strings.Contains(got, "GEMINI_DIR=\n") {
		t.Errorf("expected ANTIGRAVITY_GEMINI_DIR stripped, got:\n%s", got)
	}
	if !strings.Contains(got, "INTERNAL=1\n") {
		t.Errorf("expected REPO_MEMORY_INTERNAL=1, got:\n%s", got)
	}
	if !strings.Contains(got, "STDIN_LEN=0\n") {
		t.Errorf("expected non-nil empty stdin, got:\n%s", got)
	}

	mcpCfg, err := os.ReadFile(filepath.Join(expectedHome, ".gemini", "config", "mcp_config.json"))
	if err != nil {
		t.Fatalf("expected isolated mcp_config.json: %v", err)
	}
	if strings.TrimSpace(string(mcpCfg)) != `{"mcpServers":{}}` {
		t.Errorf("expected empty mcpServers config, got: %s", string(mcpCfg))
	}
}

func TestCheckQuotaCached_MemoryDiskAndErrorTTL(t *testing.T) {
	telemetry.ResetQuotaCacheForTesting()
	defer telemetry.ResetQuotaCacheForTesting()

	dataDir := t.TempDir()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	restoreNow := telemetry.SetNowForTesting(func() time.Time { return now })
	defer restoreNow()

	var execCalls atomic.Int32
	t.Setenv("GO_WANT_QUOTA_HELPER", "1")
	restoreLook := telemetry.SetLookPathForTesting(func(file string) (string, error) {
		return "/fake/agy", nil
	})
	defer restoreLook()

	restoreExec := telemetry.SetExecCommandForTesting(func(ctx context.Context, name string, args ...string) *exec.Cmd {
		execCalls.Add(1)
		helperArgs := append([]string{"-test.run=TestQuotaHelperProcess", "--", name}, args...)
		return exec.CommandContext(ctx, os.Args[0], helperArgs...)
	})
	defer restoreExec()

	// 1. Cold cache triggers live probe.
	qs1, err := telemetry.CheckQuotaCached(context.Background(), dataDir, 10*time.Minute)
	if err != nil || qs1 == nil {
		t.Fatalf("first CheckQuotaCached failed: qs=%+v err=%v", qs1, err)
	}
	if execCalls.Load() != 1 {
		t.Fatalf("expected 1 subprocess call, got %d", execCalls.Load())
	}

	// 2. Subsequent call within TTL hits in-memory cache.
	now = now.Add(5 * time.Minute)
	qs2, err := telemetry.CheckQuotaCached(context.Background(), dataDir, 10*time.Minute)
	if err != nil || qs2 == nil {
		t.Fatalf("memory-cached CheckQuotaCached failed: %v", err)
	}
	if execCalls.Load() != 1 {
		t.Fatalf("expected memory cache hit (still 1 call), got %d", execCalls.Load())
	}

	// 3. After resetting memory cache, disk cache (<dataDir>/quota_cache.json) serves the hit.
	telemetry.ResetQuotaCacheForTesting()
	qs3, err := telemetry.CheckQuotaCached(context.Background(), dataDir, 10*time.Minute)
	if err != nil || qs3 == nil {
		t.Fatalf("disk-cached CheckQuotaCached failed: %v", err)
	}
	if execCalls.Load() != 1 {
		t.Fatalf("expected disk cache hit (still 1 call), got %d", execCalls.Load())
	}

	// 4. After TTL expires, refreshes live.
	now = now.Add(6 * time.Minute) // total 11m
	if _, err := telemetry.CheckQuotaCached(context.Background(), dataDir, 10*time.Minute); err != nil {
		t.Fatalf("refreshed CheckQuotaCached failed: %v", err)
	}
	if execCalls.Load() != 2 {
		t.Fatalf("expected refresh after TTL (2 calls), got %d", execCalls.Load())
	}

	// 5. Context cancellation is NOT cached.
	telemetry.ResetQuotaCacheForTesting()
	_ = os.Remove(filepath.Join(dataDir, "quota_cache.json"))
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := telemetry.CheckQuotaCached(canceledCtx, dataDir, 10*time.Minute); err == nil {
		t.Fatal("expected error on canceled context")
	}
	if _, statErr := os.Stat(filepath.Join(dataDir, "quota_cache.json")); statErr == nil {
		t.Fatal("canceled context error should not be cached to disk")
	}

	// 6. Non-cancellation failures are cached for DefaultQuotaErrorCacheTTL.
	t.Setenv("GO_QUOTA_HELPER_FAIL", "1")
	execCalls.Store(0)
	if _, err := telemetry.CheckQuotaCached(context.Background(), dataDir, 10*time.Minute); err == nil {
		t.Fatal("expected simulated failure")
	}
	if execCalls.Load() != 1 {
		t.Fatalf("expected 1 failing probe, got %d", execCalls.Load())
	}
	now = now.Add(1 * time.Minute)
	if _, err := telemetry.CheckQuotaCached(context.Background(), dataDir, 10*time.Minute); err == nil {
		t.Fatal("expected cached failure within error TTL")
	}
	if execCalls.Load() != 1 {
		t.Fatalf("expected cached error hit (still 1 call), got %d", execCalls.Load())
	}
	now = now.Add(2 * time.Minute)
	t.Setenv("GO_QUOTA_HELPER_FAIL", "0")
	if _, err := telemetry.CheckQuotaCached(context.Background(), dataDir, 10*time.Minute); err != nil {
		t.Fatalf("expected recovery after error TTL: %v", err)
	}
	if execCalls.Load() != 2 {
		t.Fatalf("expected re-probe after error TTL (2 calls), got %d", execCalls.Load())
	}
}
