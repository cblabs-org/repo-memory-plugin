/*
 * repo-memory-plugin (c) 2026 cblabs-org
 * https://github.com/cblabs-org/repo-memory-plugin
 * SPDX-License-Identifier: Apache-2.0
 */

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cblabs-org/repo-memory-plugin/internal/core/tick"
)

func TestCleanupCommand_DryRunAndLive(t *testing.T) {
	dataDir := t.TempDir()
	cliDir := filepath.Join(dataDir, "agy-home", ".gemini", "antigravity-cli")
	convDir := filepath.Join(cliDir, "conversations")
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldDB := filepath.Join(convDir, "old-conv.db")
	if err := os.WriteFile(oldDB, []byte("sqlite-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(oldDB, oldTime, oldTime)

	origDry, origJSON, origDataDir := cleanupDryRun, cleanupJSON, cleanupDataDir
	defer func() {
		cleanupDryRun, cleanupJSON, cleanupDataDir = origDry, origJSON, origDataDir
	}()

	// 1. Dry-run JSON
	cleanupDryRun, cleanupJSON, cleanupDataDir = true, true, dataDir
	var buf bytes.Buffer
	cleanupCmd.SetOut(&buf)
	if err := cleanupCmd.RunE(cleanupCmd, nil); err != nil {
		t.Fatalf("dry-run cleanupCmd failed: %v", err)
	}
	var dryReport tick.CleanupReport
	if err := json.Unmarshal(buf.Bytes(), &dryReport); err != nil {
		t.Fatalf("failed to parse JSON report: %v\noutput: %s", err, buf.String())
	}
	if !dryReport.DryRun || dryReport.AgyHome.ConversationsRemoved != 1 {
		t.Fatalf("unexpected dry-run report: %+v", dryReport)
	}
	if _, err := os.Stat(oldDB); err != nil {
		t.Fatalf("dry-run must not delete %s", oldDB)
	}

	// 2. Live run
	cleanupDryRun, cleanupJSON, cleanupDataDir = false, true, dataDir
	buf.Reset()
	if err := cleanupCmd.RunE(cleanupCmd, nil); err != nil {
		t.Fatalf("live cleanupCmd failed: %v", err)
	}
	var liveReport tick.CleanupReport
	if err := json.Unmarshal(buf.Bytes(), &liveReport); err != nil {
		t.Fatalf("failed to parse live JSON report: %v", err)
	}
	if liveReport.DryRun || liveReport.AgyHome.ConversationsRemoved != 1 {
		t.Fatalf("unexpected live report: %+v", liveReport)
	}
	if _, err := os.Stat(oldDB); !os.IsNotExist(err) {
		t.Fatalf("expected %s deleted after live cleanup", oldDB)
	}
}
