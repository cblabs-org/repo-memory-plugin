/*
 * repo-memory-plugin (c) 2026 cblabs-org
 * https://github.com/cblabs-org/repo-memory-plugin
 * SPDX-License-Identifier: Apache-2.0
 */

package telemetry

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestIsSafeConversationID(t *testing.T) {
	valid := []string{
		"89350aa3-c07a-4c99-9714-740202b9ddba",
		"conv-123_abc",
		"session.1",
	}
	for _, id := range valid {
		if !IsSafeConversationID(id) {
			t.Errorf("expected %q to be safe", id)
		}
	}

	invalid := []string{
		"",
		"   ",
		".",
		"..",
		"../secret",
		"a/b",
		`a\b`,
		"a..b",
		"leading ",
		"bad\x00id",
	}
	for _, id := range invalid {
		if IsSafeConversationID(id) {
			t.Errorf("expected %q to be rejected", id)
		}
	}
}

func makeFakeAgySession(t *testing.T, cliDir, convID string, dbMtime, walMtime time.Time) {
	t.Helper()
	convDir := filepath.Join(cliDir, "conversations")
	brainDir := filepath.Join(cliDir, "brain", convID, ".system_generated", "logs")
	presDir := filepath.Join(cliDir, "presence")
	for _, d := range []string{convDir, brainDir, presDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeWithTime := func(path, content string, mtime time.Time) {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	writeWithTime(filepath.Join(convDir, convID+".db"), "sqlite-bytes", dbMtime)
	writeWithTime(filepath.Join(convDir, convID+".db-wal"), "wal-bytes-123456", walMtime)
	writeWithTime(filepath.Join(convDir, convID+".db-shm"), "shm", walMtime)
	writeWithTime(filepath.Join(convDir, convID+".db-journal"), "jrn", dbMtime)
	writeWithTime(filepath.Join(brainDir, "transcript.jsonl"), "{}\n", dbMtime)
	writeWithTime(filepath.Join(presDir, convID+".lock"), "", dbMtime)
	if err := os.Chtimes(filepath.Join(cliDir, "brain", convID), dbMtime, dbMtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(cliDir, "brain", convID, ".system_generated"), dbMtime, dbMtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(brainDir, dbMtime, dbMtime); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveAgyConversation(t *testing.T) {
	dataDir := t.TempDir()
	agyHome := filepath.Join(dataDir, "agy-home")
	cliDir := filepath.Join(agyHome, ".gemini", "antigravity-cli")
	cfgFile := filepath.Join(agyHome, ".gemini", "config", "mcp_config.json")
	builtinFile := filepath.Join(cliDir, "builtin", "keep.txt")
	keychainTarget := filepath.Join(dataDir, "real-keychains")
	keychainLink := filepath.Join(agyHome, "Library", "Keychains")

	for _, d := range []string{filepath.Dir(cfgFile), filepath.Dir(builtinFile), keychainTarget, filepath.Dir(keychainLink)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(cfgFile, []byte(`{"mcpServers":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(builtinFile, []byte("builtin"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(keychainTarget, keychainLink); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	makeFakeAgySession(t, cliDir, "conv-target", now, now)
	makeFakeAgySession(t, cliDir, "conv-sibling", now, now)

	// Path traversal attempt must be ignored safely.
	if files, bytes := RemoveAgyConversation(agyHome, "../config"); files != 0 || bytes != 0 {
		t.Fatalf("expected traversal ID to be ignored, got files=%d bytes=%d", files, bytes)
	}

	files, bytes := RemoveAgyConversation(agyHome, "conv-target")
	if files == 0 || bytes == 0 {
		t.Fatalf("expected removed files/bytes > 0, got files=%d bytes=%d", files, bytes)
	}

	for _, p := range []string{
		filepath.Join(cliDir, "conversations", "conv-target.db"),
		filepath.Join(cliDir, "conversations", "conv-target.db-wal"),
		filepath.Join(cliDir, "conversations", "conv-target.db-shm"),
		filepath.Join(cliDir, "conversations", "conv-target.db-journal"),
		filepath.Join(cliDir, "brain", "conv-target"),
		filepath.Join(cliDir, "presence", "conv-target.lock"),
	} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("expected %s to be deleted, err=%v", p, err)
		}
	}

	// Sibling, config, builtin, and Keychains symlink must stay intact.
	for _, keep := range []string{
		filepath.Join(cliDir, "conversations", "conv-sibling.db"),
		filepath.Join(cliDir, "brain", "conv-sibling", ".system_generated", "logs", "transcript.jsonl"),
		filepath.Join(cliDir, "presence", "conv-sibling.lock"),
		cfgFile,
		builtinFile,
		keychainLink,
	} {
		if _, err := os.Lstat(keep); err != nil {
			t.Errorf("expected %s to remain intact, err=%v", keep, err)
		}
	}
}

func TestPruneAgyHome_ProtectsActiveAndCompactsSummaries(t *testing.T) {
	dataDir := t.TempDir()
	agyHome := filepath.Join(dataDir, "agy-home")
	cliDir := filepath.Join(agyHome, ".gemini", "antigravity-cli")

	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-2 * time.Hour)
	freshTime := now.Add(-2 * time.Minute)

	// Stale session (all files 2h old) -> MUST be removed.
	makeFakeAgySession(t, cliDir, "conv-stale", oldTime, oldTime)
	// Active session (.db is 2h old, .db-wal is 2m old) -> MUST be preserved!
	makeFakeAgySession(t, cliDir, "conv-active-wal", oldTime, freshTime)

	// Crash logs & implicit pb files.
	crashesDir := filepath.Join(cliDir, "crashes")
	implicitDir := filepath.Join(cliDir, "implicit")
	_ = os.MkdirAll(crashesDir, 0o755)
	_ = os.MkdirAll(implicitDir, 0o755)
	oldCrash := filepath.Join(crashesDir, "crash_old.log")
	newCrash := filepath.Join(crashesDir, "crash_new.log")
	oldPB := filepath.Join(implicitDir, "old.pb")
	newPB := filepath.Join(implicitDir, "new.pb")
	for _, f := range []struct {
		path string
		mt   time.Time
	}{
		{oldCrash, oldTime},
		{newCrash, freshTime},
		{oldPB, oldTime},
		{newPB, freshTime},
	} {
		if err := os.WriteFile(f.path, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(f.path, f.mt, f.mt); err != nil {
			t.Fatal(err)
		}
	}

	// Real SQLite conversation_summaries.db.
	sumDB := filepath.Join(cliDir, "conversation_summaries.db")
	db, err := sql.Open("sqlite", sumDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, last_modified_time DATETIME NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO conversation_summaries (conversation_id, last_modified_time) VALUES (?, ?), (?, ?), (?, ?)`,
		"conv-stale", oldTime,
		"conv-active-wal", oldTime,
		"conv-ghost-row", oldTime,
	); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// 1. Dry-run must report counts without mutating anything.
	dryRes, err := PruneAgyHome(dataDir, AgyPruneOptions{MinAge: 30 * time.Minute, Now: now, DryRun: true})
	if err != nil {
		t.Fatalf("dry-run PruneAgyHome failed: %v", err)
	}
	if dryRes.ConversationsRemoved != 1 || dryRes.ConversationsSkippedActive != 1 {
		t.Fatalf("unexpected dry-run counts: %+v", dryRes)
	}
	if dryRes.SummaryRowsPruned != 2 {
		t.Fatalf("expected 2 summary rows to be pruned (stale + ghost), got %d", dryRes.SummaryRowsPruned)
	}
	if _, err := os.Stat(filepath.Join(cliDir, "conversations", "conv-stale.db")); err != nil {
		t.Fatalf("dry-run must not delete conv-stale.db: %v", err)
	}

	// 2. Real prune.
	res, err := PruneAgyHome(dataDir, AgyPruneOptions{MinAge: 30 * time.Minute, Now: now})
	if err != nil {
		t.Fatalf("PruneAgyHome failed: %v", err)
	}
	if res.ConversationsRemoved != 1 || res.ConversationsSkippedActive != 1 || res.SummaryRowsPruned != 2 {
		t.Fatalf("unexpected prune result: %+v", res)
	}

	// Verify stale gone, active preserved.
	if _, err := os.Stat(filepath.Join(cliDir, "conversations", "conv-stale.db")); !os.IsNotExist(err) {
		t.Errorf("expected conv-stale.db deleted")
	}
	if _, err := os.Stat(filepath.Join(cliDir, "conversations", "conv-active-wal.db")); err != nil {
		t.Errorf("expected conv-active-wal.db preserved, err=%v", err)
	}
	if _, err := os.Stat(oldCrash); !os.IsNotExist(err) {
		t.Errorf("expected old crash log deleted")
	}
	if _, err := os.Stat(newCrash); err != nil {
		t.Errorf("expected new crash log preserved")
	}
	if _, err := os.Stat(oldPB); !os.IsNotExist(err) {
		t.Errorf("expected old implicit pb deleted")
	}
	if _, err := os.Stat(newPB); err != nil {
		t.Errorf("expected new implicit pb preserved")
	}

	// Verify conversation_summaries.db kept only conv-active-wal.
	db, err = sql.Open("sqlite", sumDB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var remaining []string
	rows, err := db.Query(`SELECT conversation_id FROM conversation_summaries`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		remaining = append(remaining, id)
	}
	rows.Close()
	if len(remaining) != 1 || remaining[0] != "conv-active-wal" {
		t.Fatalf("expected only [conv-active-wal] in summaries DB, got %v", remaining)
	}
}
