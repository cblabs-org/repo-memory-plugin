/*
 * repo-memory-plugin (c) 2026 cblabs-org
 *
 * https://github.com/cblabs-org/repo-memory-plugin
 *
 * SPDX-License-Identifier: Apache-2.0
 *
 * Module: internal/core/telemetry/agy_cleanup.go
 * Description: Safe as-you-go and periodic cleanup for ephemeral session data
 *              accumulated inside the isolated <dataDir>/agy-home directory.
 *
 * Exported Types / Functions:
 * - DefaultAgySessionMaxAge: Default minimum age before pruning agy-home sessions (30m).
 * - AgyPruneOptions:         Configures age thresholds, clock override, and dry-run mode.
 * - AgyPruneResult:          Summarizes pruned conversations, files, summary rows, and reclaimed bytes.
 * - IsSafeConversationID():  Validates a conversation ID against path traversal characters.
 * - RemoveAgyConversation(): Removes on-disk conversation DB, WAL/SHM, brain, and presence files for one session.
 * - PruneAgyHome():          Prunes stale agy-home sessions, crash/implicit leftovers, and compacts conversation_summaries.db.
 */

package telemetry

import (
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cblabs-org/repo-memory-plugin/internal/core/config"
	_ "modernc.org/sqlite"
)

// DefaultAgySessionMaxAge is the minimum age a session's newest file must reach
// before periodic cleanup considers it stale (well above the 5m CLI print timeout).
const DefaultAgySessionMaxAge = 30 * time.Minute

// AgyPruneOptions controls periodic pruning of <dataDir>/agy-home/.gemini/antigravity-cli.
type AgyPruneOptions struct {
	MinAge time.Duration // Minimum inactivity age before a session or leftover file is removed (default 30m).
	Now    time.Time     // Optional reference clock override for deterministic tests.
	DryRun bool          // When true, compute counts and bytes without modifying disk or SQLite.
}

// AgyPruneResult reports what PruneAgyHome removed (or would remove in dry-run mode).
type AgyPruneResult struct {
	ConversationsRemoved       int   `json:"conversations_removed"`        // Count of stale conversations pruned.
	ConversationsSkippedActive int   `json:"conversations_skipped_active"` // Count of recent/active conversations preserved.
	FilesRemoved               int   `json:"files_removed"`                // Total files removed across conversations, brain, presence, crashes, implicit.
	SummaryRowsPruned          int   `json:"summary_rows_pruned"`          // Rows removed from conversation_summaries.db.
	BytesReclaimed             int64 `json:"bytes_reclaimed"`              // Approximate bytes reclaimed on disk.
}

// IsSafeConversationID returns true when id is a non-empty single path segment
// containing no separators, parent traversal, or NUL bytes.
func IsSafeConversationID(id string) bool {
	if id == "" || strings.TrimSpace(id) != id {
		return false
	}
	if id == "." || id == ".." {
		return false
	}
	if strings.ContainsAny(id, "/\\\x00") || strings.Contains(id, "..") {
		return false
	}
	return true
}

// RemoveAgyConversation deletes all on-disk ephemeral artifacts for a single conversation ID
// inside isolatedHome/.gemini/antigravity-cli (conversations/*.db*, brain/<id>, presence/<id>*).
// It never touches .gemini/config/, builtin/, or Library/Keychains.
func RemoveAgyConversation(isolatedHome, convID string) (int, int64) {
	if strings.TrimSpace(isolatedHome) == "" || !IsSafeConversationID(convID) {
		return 0, 0
	}

	cliDir := filepath.Join(isolatedHome, ".gemini", "antigravity-cli")
	filesRemoved := 0
	var bytesRemoved int64

	removeFile := func(path string) {
		fi, err := os.Lstat(path)
		if err != nil {
			return
		}
		if fi.IsDir() {
			return
		}
		size := fi.Size()
		if err := os.Remove(path); err == nil {
			filesRemoved++
			bytesRemoved += size
		}
	}

	removeDir := func(dir string) {
		if _, err := os.Lstat(dir); err != nil {
			return
		}
		cnt, sz := tallyPath(dir)
		if err := os.RemoveAll(dir); err == nil {
			filesRemoved += cnt
			bytesRemoved += sz
		}
	}

	for _, suffix := range []string{".db", ".db-wal", ".db-shm", ".db-journal"} {
		removeFile(filepath.Join(cliDir, "conversations", convID+suffix))
	}
	removeDir(filepath.Join(cliDir, "brain", convID))
	removeFile(filepath.Join(cliDir, "presence", convID+".lock"))
	removeDir(filepath.Join(cliDir, "presence", convID))

	return filesRemoved, bytesRemoved
}

// PruneAgyHome removes stale conversations, crash logs, and implicit state files from
// <dataDir>/agy-home/.gemini/antigravity-cli and compacts conversation_summaries.db.
// Config, Keychains symlink, and builtin/ are never modified.
func PruneAgyHome(dataDir string, opts AgyPruneOptions) (AgyPruneResult, error) {
	var res AgyPruneResult

	if strings.TrimSpace(dataDir) == "" {
		dataDir = config.DataDir()
	}
	if strings.TrimSpace(dataDir) == "" {
		return res, nil
	}

	minAge := opts.MinAge
	if minAge <= 0 {
		minAge = DefaultAgySessionMaxAge
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}

	agyHome := filepath.Join(dataDir, "agy-home")
	cliDir := filepath.Join(agyHome, ".gemini", "antigravity-cli")
	if _, err := os.Stat(cliDir); os.IsNotExist(err) {
		return res, nil
	}

	// --- Step 1: Collect unique conversation IDs across conversations/, brain/, and presence/ ---
	convIDs := make(map[string]struct{})
	addConvDirEntries := func(sub string, stripFn func(string) (string, bool)) {
		entries, err := os.ReadDir(filepath.Join(cliDir, sub))
		if err != nil {
			return
		}
		for _, e := range entries {
			if id, ok := stripFn(e.Name()); ok && IsSafeConversationID(id) {
				convIDs[id] = struct{}{}
			}
		}
	}

	addConvDirEntries("conversations", stripAgyDBSuffix)
	addConvDirEntries("brain", func(name string) (string, bool) {
		return name, name != "" && !strings.HasPrefix(name, ".")
	})
	addConvDirEntries("presence", func(name string) (string, bool) {
		if strings.HasSuffix(name, ".lock") {
			return strings.TrimSuffix(name, ".lock"), true
		}
		return name, name != "" && !strings.HasPrefix(name, ".")
	})

	// --- Step 2: Prune stale conversations, preserving any with a recent file modification ---
	remainingIDs := make(map[string]struct{})
	for convID := range convIDs {
		newest, files, bytes := inspectAgyConversation(cliDir, convID)
		if files == 0 && newest.IsZero() {
			continue
		}
		if !newest.IsZero() && now.Sub(newest) < minAge {
			res.ConversationsSkippedActive++
			remainingIDs[convID] = struct{}{}
			continue
		}

		res.ConversationsRemoved++
		if opts.DryRun {
			res.FilesRemoved += files
			res.BytesReclaimed += bytes
			continue
		}
		rmFiles, rmBytes := RemoveAgyConversation(agyHome, convID)
		res.FilesRemoved += rmFiles
		res.BytesReclaimed += rmBytes
		if hasAnyConversationArtifact(cliDir, convID) {
			remainingIDs[convID] = struct{}{}
		}
	}

	// --- Step 3: Prune stale crash logs and implicit protobuf files ---
	pruneOldMatchingFiles(filepath.Join(cliDir, "crashes"), func(name string) bool {
		return strings.HasPrefix(name, "crash_") && strings.HasSuffix(name, ".log")
	}, now, minAge, opts.DryRun, &res)
	pruneOldMatchingFiles(filepath.Join(cliDir, "implicit"), func(name string) bool {
		return strings.HasSuffix(name, ".pb")
	}, now, minAge, opts.DryRun, &res)

	// --- Step 4: Prune orphan rows from conversation_summaries.db and compact ---
	dbPath := filepath.Join(cliDir, "conversation_summaries.db")
	if _, err := os.Stat(dbPath); err == nil {
		// Also include any conversation IDs still present in conversations/ on disk (e.g. spawned mid-prune).
		if entries, err := os.ReadDir(filepath.Join(cliDir, "conversations")); err == nil {
			for _, e := range entries {
				if id, ok := stripAgyDBSuffix(e.Name()); ok && IsSafeConversationID(id) {
					if !opts.DryRun {
						remainingIDs[id] = struct{}{}
					}
				}
			}
		}

		prunedRows, reclaimedDBBytes, err := pruneSummaryDB(dbPath, remainingIDs, opts.DryRun)
		if err != nil {
			return res, err
		}
		res.SummaryRowsPruned = prunedRows
		res.BytesReclaimed += reclaimedDBBytes
	}

	return res, nil
}

func stripAgyDBSuffix(name string) (string, bool) {
	for _, suffix := range []string{".db-wal", ".db-shm", ".db-journal", ".db"} {
		if strings.HasSuffix(name, suffix) {
			id := strings.TrimSuffix(name, suffix)
			return id, id != ""
		}
	}
	return "", false
}

func hasAnyConversationArtifact(cliDir, convID string) bool {
	for _, suffix := range []string{".db", ".db-wal", ".db-shm", ".db-journal"} {
		if _, err := os.Lstat(filepath.Join(cliDir, "conversations", convID+suffix)); err == nil {
			return true
		}
	}
	if _, err := os.Lstat(filepath.Join(cliDir, "brain", convID)); err == nil {
		return true
	}
	if _, err := os.Lstat(filepath.Join(cliDir, "presence", convID+".lock")); err == nil {
		return true
	}
	return false
}

func inspectAgyConversation(cliDir, convID string) (newest time.Time, files int, bytes int64) {
	updateNewest := func(t time.Time) {
		if t.After(newest) {
			newest = t
		}
	}

	for _, suffix := range []string{".db", ".db-wal", ".db-shm", ".db-journal"} {
		p := filepath.Join(cliDir, "conversations", convID+suffix)
		if fi, err := os.Lstat(p); err == nil && !fi.IsDir() {
			files++
			bytes += fi.Size()
			updateNewest(fi.ModTime())
		}
	}

	brainDir := filepath.Join(cliDir, "brain", convID)
	if fi, err := os.Lstat(brainDir); err == nil {
		updateNewest(fi.ModTime())
		bFiles, bBytes, bNewest := tallyPathWithNewest(brainDir)
		files += bFiles
		bytes += bBytes
		updateNewest(bNewest)
	}

	lockPath := filepath.Join(cliDir, "presence", convID+".lock")
	if fi, err := os.Lstat(lockPath); err == nil && !fi.IsDir() {
		files++
		bytes += fi.Size()
		updateNewest(fi.ModTime())
	}

	presDir := filepath.Join(cliDir, "presence", convID)
	if fi, err := os.Lstat(presDir); err == nil {
		updateNewest(fi.ModTime())
		pFiles, pBytes, pNewest := tallyPathWithNewest(presDir)
		files += pFiles
		bytes += pBytes
		updateNewest(pNewest)
	}

	return newest, files, bytes
}

func tallyPath(root string) (int, int64) {
	files, bytes, _ := tallyPathWithNewest(root)
	return files, bytes
}

func tallyPathWithNewest(root string) (int, int64, time.Time) {
	files := 0
	var bytes int64
	var newest time.Time
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		if !d.IsDir() {
			files++
			bytes += info.Size()
		}
		return nil
	})
	return files, bytes, newest
}

func pruneOldMatchingFiles(dir string, match func(string) bool, now time.Time, minAge time.Duration, dryRun bool, res *AgyPruneResult) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !match(e.Name()) {
			continue
		}
		full := filepath.Join(dir, e.Name())
		fi, err := os.Lstat(full)
		if err != nil || fi.IsDir() {
			continue
		}
		if now.Sub(fi.ModTime()) < minAge {
			continue
		}
		if dryRun {
			res.FilesRemoved++
			res.BytesReclaimed += fi.Size()
			continue
		}
		size := fi.Size()
		if err := os.Remove(full); err == nil {
			res.FilesRemoved++
			res.BytesReclaimed += size
		}
	}
}

func sqliteTotalSize(dbPath string) int64 {
	var total int64
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if fi, err := os.Stat(dbPath + suffix); err == nil {
			total += fi.Size()
		}
	}
	return total
}

func pruneSummaryDB(dbPath string, keepIDs map[string]struct{}, dryRun bool) (int, int64, error) {
	dsn := dbPath
	if dryRun {
		dsn = fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(2000)", dbPath)
	} else {
		dsn = fmt.Sprintf("%s?_pragma=busy_timeout(2000)", dbPath)
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return 0, 0, nil // Non-fatal if DB cannot be opened
	}
	defer db.Close()

	var tableName string
	err = db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='conversation_summaries'`).Scan(&tableName)
	if err != nil {
		return 0, 0, nil
	}

	rows, err := db.Query(`SELECT conversation_id FROM conversation_summaries`)
	if err != nil {
		return 0, 0, nil
	}
	var toDelete []string
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr != nil {
			continue
		}
		if _, keep := keepIDs[id]; !keep {
			toDelete = append(toDelete, id)
		}
	}
	rows.Close()

	if len(toDelete) == 0 || dryRun {
		return len(toDelete), 0, nil
	}

	sizeBefore := sqliteTotalSize(dbPath)
	deleted := 0

	const batchSize = 500
	for i := 0; i < len(toDelete); i += batchSize {
		end := i + batchSize
		if end > len(toDelete) {
			end = len(toDelete)
		}
		chunk := toDelete[i:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for j, id := range chunk {
			placeholders[j] = "?"
			args[j] = id
		}
		query := fmt.Sprintf("DELETE FROM conversation_summaries WHERE conversation_id IN (%s)", strings.Join(placeholders, ","))
		execRes, err := db.Exec(query, args...)
		if err != nil {
			break
		}
		if n, err := execRes.RowsAffected(); err == nil {
			deleted += int(n)
		}
	}

	var reclaimed int64
	if deleted > 0 {
		_, _ = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE);`)
		_, _ = db.Exec(`VACUUM;`)
		sizeAfter := sqliteTotalSize(dbPath)
		if sizeBefore > sizeAfter {
			reclaimed = sizeBefore - sizeAfter
		}
	}

	return deleted, reclaimed, nil
}
