/*
 * repo-memory-plugin (c) 2026 cblabs-org
 *
 * https://github.com/cblabs-org/repo-memory-plugin
 *
 * SPDX-License-Identifier: Apache-2.0
 *
 * Module: internal/core/tick/cleanup.go
 * Description: Periodic cleanup engine for ephemeral machine-local state under
 *              <data-dir>: stale agy-home sessions, captured queue copies, aged
 *              raw Claude Code transcript mirrors, completed/dead jobs, probe
 *              logs, and abandoned 64-character hex repository directories.
 *
 * Exported Types / Functions:
 * - DefaultCleanupInterval:        Default cadence (1h) between automatic cleanups during tick.
 * - DefaultQueueCleanupGraceAge:   Minimum age (15m) before pruning captured queue files.
 * - DefaultJobsRetentionAge:       Retention age (7d) for done/dead rows in jobs.sqlite.
 * - DefaultRawRetentionAge:        Retention age (30d) for raw/claude-code transcript mirrors.
 * - DefaultOrphanRepoMaxAge:       Minimum inactivity age (7d) before pruning unregistered hex repo dirs.
 * - CleanupOptions:                Configures retention thresholds, clock override, and dry-run mode.
 * - RepoCleanupReport:             Per-repository cleanup metrics and skip counts.
 * - CleanupReport:                 Full summary of a cleanup pass.
 * - CleanupState:                  Persisted timestamp and last report in cleanup_state.json.
 * - RunCleanup():                  Executes one cleanup pass (or dry-run preview).
 * - RunPeriodicCleanupIfDue():     Runs RunCleanup if the configured interval has elapsed since LastRunAt.
 */

package tick

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/cblabs-org/repo-memory-plugin/internal/core/config"
	"github.com/cblabs-org/repo-memory-plugin/internal/core/episode"
	"github.com/cblabs-org/repo-memory-plugin/internal/core/jobs"
	"github.com/cblabs-org/repo-memory-plugin/internal/core/spool"
	"github.com/cblabs-org/repo-memory-plugin/internal/core/telemetry"
)

const (
	// DefaultCleanupInterval is how often background tick runs periodic cleanup.
	DefaultCleanupInterval = 1 * time.Hour
	// DefaultQueueCleanupGraceAge is the minimum age a queue/*.jsonl file must reach before periodic removal.
	DefaultQueueCleanupGraceAge = 15 * time.Minute
	// DefaultJobsRetentionAge is how long completed (done/dead) job rows are kept in jobs.sqlite.
	DefaultJobsRetentionAge = 7 * 24 * time.Hour
	// DefaultRawRetentionAge is how long raw/claude-code transcript mirrors are retained.
	DefaultRawRetentionAge = 30 * 24 * time.Hour
	// DefaultOrphanRepoMaxAge is how long an unregistered 64-char hex repo dir must remain inactive before removal.
	DefaultOrphanRepoMaxAge = 7 * 24 * time.Hour
)

// CleanupOptions configures thresholds and mode for RunCleanup.
type CleanupOptions struct {
	AgyMaxAge    time.Duration // Minimum age for agy-home sessions (default 30m).
	QueueMaxAge  time.Duration // Minimum age for captured queue/*.jsonl files (default 15m).
	JobsMaxAge   time.Duration // Minimum age for terminal jobs.sqlite rows (default 7d).
	RawMaxAge    time.Duration // Minimum age for raw/claude-code files (default 30d).
	OrphanMaxAge time.Duration // Minimum age for unregistered 64-char hex repo dirs (default 7d).
	Now          time.Time     // Optional reference clock override for deterministic tests.
	DryRun       bool          // When true, report actions without modifying disk or SQLite.
}

// RepoCleanupReport summarizes cleanup results for one enrolled repository.
type RepoCleanupReport struct {
	RepoID                     string `json:"repo_id"`
	RootPath                   string `json:"root_path"`
	RootMissing                bool   `json:"root_missing,omitempty"`
	QueueFilesRemoved          int    `json:"queue_files_removed"`
	QueueFilesSkippedUncaptured int   `json:"queue_files_skipped_uncaptured"`
	QueueFilesSkippedActive    int    `json:"queue_files_skipped_active"`
	RawFilesRemoved            int    `json:"raw_files_removed"`
	JobsPruned                 int    `json:"jobs_pruned"`
	ProbeLogsRemoved           int    `json:"probe_logs_removed"`
	BytesReclaimed             int64  `json:"bytes_reclaimed"`
}

// CleanupReport captures the complete outcome of a cleanup run.
type CleanupReport struct {
	DryRun              bool                     `json:"dry_run"`
	RunAt               time.Time                `json:"run_at"`
	AgyHome             telemetry.AgyPruneResult `json:"agy_home"`
	Repos               []RepoCleanupReport      `json:"repos,omitempty"`
	OrphanDirsRemoved   int                      `json:"orphan_dirs_removed"`
	OrphanDirsSkipped   int                      `json:"orphan_dirs_skipped"`
	TotalBytesReclaimed int64                    `json:"total_bytes_reclaimed"`
	Warnings            []string                 `json:"warnings,omitempty"`
}

// CleanupState persists the last periodic cleanup timestamp and summary at <dataDir>/cleanup_state.json.
type CleanupState struct {
	LastRunAt  time.Time      `json:"last_run_at"`
	LastReport *CleanupReport `json:"last_report,omitempty"`
}

func normalizeCleanupOptions(opts CleanupOptions) CleanupOptions {
	if opts.AgyMaxAge <= 0 {
		opts.AgyMaxAge = telemetry.DefaultAgySessionMaxAge
	}
	if opts.QueueMaxAge <= 0 {
		opts.QueueMaxAge = DefaultQueueCleanupGraceAge
	}
	if opts.JobsMaxAge <= 0 {
		opts.JobsMaxAge = DefaultJobsRetentionAge
	}
	if opts.RawMaxAge <= 0 {
		opts.RawMaxAge = DefaultRawRetentionAge
	}
	if opts.OrphanMaxAge <= 0 {
		opts.OrphanMaxAge = DefaultOrphanRepoMaxAge
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now().UTC()
	}
	return opts
}

func cleanupStatePath(dataDir string) string {
	return filepath.Join(dataDir, "cleanup_state.json")
}

// RunPeriodicCleanupIfDue executes RunCleanup when at least interval has passed since
// the previous recorded cleanup in <dataDir>/cleanup_state.json.
func RunPeriodicCleanupIfDue(ctx context.Context, dataDir string, interval time.Duration, opts CleanupOptions) (*CleanupReport, bool, error) {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = config.DataDir()
	}
	if interval <= 0 {
		interval = DefaultCleanupInterval
	}
	opts = normalizeCleanupOptions(opts)

	if data, err := os.ReadFile(cleanupStatePath(dataDir)); err == nil {
		var st CleanupState
		if json.Unmarshal(data, &st) == nil && !st.LastRunAt.IsZero() && opts.Now.Sub(st.LastRunAt) < interval {
			return nil, false, nil
		}
	}

	report, err := RunCleanup(ctx, dataDir, opts)
	return report, true, err
}

// RunCleanup executes all safe cleanup phases across <dataDir>.
// It never touches .memory/, episodes/, evidence/notes/, user-dossiers/, state/ (except stamping
// captured offsets on existing cursor_*.json), ledgers/, index.db*, quarantine/, registry.json,
// config.yaml, quota_cache.json, tick.lock, backups/, or agy-home config/Keychains/builtin.
func RunCleanup(ctx context.Context, dataDir string, opts CleanupOptions) (*CleanupReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(dataDir) == "" {
		dataDir = config.DataDir()
	}
	opts = normalizeCleanupOptions(opts)

	report := &CleanupReport{
		DryRun: opts.DryRun,
		RunAt:  opts.Now.UTC(),
	}

	// --- Phase 1: Prune stale agy-home sessions and compact conversation_summaries.db ---
	agyRes, agyErr := telemetry.PruneAgyHome(dataDir, telemetry.AgyPruneOptions{
		MinAge: opts.AgyMaxAge,
		Now:    opts.Now,
		DryRun: opts.DryRun,
	})
	report.AgyHome = agyRes
	report.TotalBytesReclaimed += agyRes.BytesReclaimed
	if agyErr != nil {
		report.Warnings = append(report.Warnings, fmt.Sprintf("agy-home cleanup warning: %v", agyErr))
	}

	// --- Phase 2: Load registry and clean per-repository ephemeral state ---
	regPath := config.RegistryPath(dataDir)
	regFileExists := false
	if fi, err := os.Stat(regPath); err == nil && !fi.IsDir() {
		regFileExists = true
	}

	reg, regErr := config.LoadRegistry(dataDir)
	if regErr != nil {
		report.Warnings = append(report.Warnings, fmt.Sprintf("registry unreadable (%v); skipping per-repo and orphan cleanup", regErr))
		return report, nil
	}

	registeredRepoIDs := make(map[string]config.RegistryEntry)
	for _, entry := range reg {
		if entry.RepoID == "" {
			continue
		}
		if _, exists := registeredRepoIDs[entry.RepoID]; !exists {
			registeredRepoIDs[entry.RepoID] = entry
		}
	}

	repoIDs := make([]string, 0, len(registeredRepoIDs))
	for rid := range registeredRepoIDs {
		repoIDs = append(repoIDs, rid)
	}
	sort.Strings(repoIDs)

	for _, repoID := range repoIDs {
		if err := ctx.Err(); err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("cleanup interrupted: %v", err))
			break
		}
		entry := registeredRepoIDs[repoID]
		rr := cleanupRepoDir(ctx, dataDir, entry, opts)
		if rr.RootMissing {
			report.Warnings = append(report.Warnings, fmt.Sprintf("registered root_path missing for repo %s: %s", repoID, entry.RootPath))
		}
		report.Repos = append(report.Repos, rr)
		report.TotalBytesReclaimed += rr.BytesReclaimed
	}

	// --- Phase 3: Remove stale unregistered 64-char hex directories (only when registry is valid & non-empty) ---
	if regFileExists && len(registeredRepoIDs) > 0 && ctx.Err() == nil {
		topEntries, err := os.ReadDir(dataDir)
		if err == nil {
			for _, e := range topEntries {
				if err := ctx.Err(); err != nil {
					report.Warnings = append(report.Warnings, fmt.Sprintf("orphan cleanup interrupted: %v", err))
					break
				}
				if !e.IsDir() {
					continue
				}
				name := e.Name()
				if !isHexRepoID(name) {
					continue
				}
				if _, enrolled := registeredRepoIDs[name]; enrolled {
					continue
				}

				dirPath := filepath.Join(dataDir, name)
				newest, totalBytes, hasUserDossiers := inspectOrphanRepoDir(dirPath)
				if hasUserDossiers || (!newest.IsZero() && opts.Now.Sub(newest) < opts.OrphanMaxAge) {
					report.OrphanDirsSkipped++
					continue
				}

				if !opts.DryRun {
					if err := os.RemoveAll(dirPath); err != nil {
						report.Warnings = append(report.Warnings, fmt.Sprintf("failed to remove orphan dir %s: %v", name, err))
						report.OrphanDirsSkipped++
						continue
					}
				}
				report.OrphanDirsRemoved++
				report.TotalBytesReclaimed += totalBytes
			}
		}
	}

	// --- Phase 4: Persist cleanup_state.json when not dry-run ---
	if !opts.DryRun {
		_ = saveCleanupState(dataDir, CleanupState{
			LastRunAt:  report.RunAt,
			LastReport: report,
		})
	}

	return report, nil
}

func cleanupRepoDir(ctx context.Context, dataDir string, entry config.RegistryEntry, opts CleanupOptions) RepoCleanupReport {
	rr := RepoCleanupReport{
		RepoID:   entry.RepoID,
		RootPath: entry.RootPath,
	}
	if entry.RootPath != "" {
		if _, err := os.Stat(entry.RootPath); os.IsNotExist(err) {
			rr.RootMissing = true
		}
	}

	repoDataDir := filepath.Join(dataDir, entry.RepoID)
	if _, err := os.Stat(repoDataDir); os.IsNotExist(err) {
		return rr
	}

	// --- Step 1: Collect active capture job convIDs and captured episode IDs ---
	activeConvIDs := make(map[string]bool)
	jobsDBPath := filepath.Join(repoDataDir, "jobs.sqlite")
	hasJobsDB := false
	if _, err := os.Stat(jobsDBPath); err == nil {
		hasJobsDB = true
		if store, openErr := jobs.Open(jobsDBPath); openErr == nil {
			if active, actErr := store.ActiveConversationIDs(ctx, jobs.KindCapture); actErr == nil {
				activeConvIDs = active
			}
			_ = store.Close()
		}
	}

	capturedConvIDs := collectCapturedConversationIDs(dataDir, entry.RepoID)

	// --- Step 2: Clean captured queue/*.jsonl files (skipping recent, active, and uncaptured) ---
	queueDir := filepath.Join(repoDataDir, "queue")
	stateDir := filepath.Join(repoDataDir, "state")
	if qEntries, err := os.ReadDir(queueDir); err == nil {
		for _, qe := range qEntries {
			if qe.IsDir() || !strings.HasSuffix(qe.Name(), ".jsonl") {
				continue
			}
			convID := strings.TrimSuffix(qe.Name(), ".jsonl")
			queuePath := filepath.Join(queueDir, qe.Name())
			fi, statErr := os.Stat(queuePath)
			if statErr != nil || fi.IsDir() {
				continue
			}

			if opts.Now.Sub(fi.ModTime()) < opts.QueueMaxAge {
				rr.QueueFilesSkippedActive++
				continue
			}
			if activeConvIDs[convID] {
				rr.QueueFilesSkippedActive++
				continue
			}

			cursorPath := filepath.Join(stateDir, fmt.Sprintf("cursor_%s.json", convID))
			cursor, _ := spool.LoadCopyState(cursorPath)
			isCaptured := capturedConvIDs[convID] ||
				(cursor != nil && cursor.CapturedOffset > 0 && cursor.CapturedOffset == fi.Size())
			if !isCaptured {
				rr.QueueFilesSkippedUncaptured++
				continue
			}

			if !opts.DryRun {
				if cursor != nil && cursor.ByteOffset == fi.Size() &&
					(cursor.CapturedOffset != cursor.ByteOffset || cursor.CapturedHash != cursor.PrefixHash) {
					if markErr := spool.MarkCaptured(stateDir, convID, cursor.ByteOffset, cursor.PrefixHash); markErr != nil {
						rr.QueueFilesSkippedActive++
						continue
					}
				}
				if rmErr := os.Remove(queuePath); rmErr != nil {
					continue
				}
			}
			rr.QueueFilesRemoved++
			rr.BytesReclaimed += fi.Size()
		}
	}

	// --- Step 3: Clean aged raw/claude-code/ transcript mirrors ---
	rawDir := filepath.Join(repoDataDir, "raw", "claude-code")
	if _, err := os.Stat(rawDir); err == nil {
		var dirsToCheck []string
		_ = filepath.WalkDir(rawDir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if d.IsDir() {
				if path != rawDir {
					dirsToCheck = append(dirsToCheck, path)
				}
				return nil
			}
			info, infoErr := d.Info()
			if infoErr != nil || !info.Mode().IsRegular() {
				return nil
			}
			if opts.Now.Sub(info.ModTime()) < opts.RawMaxAge {
				return nil
			}
			if !opts.DryRun {
				if err := os.Remove(path); err != nil {
					return nil
				}
			}
			rr.RawFilesRemoved++
			rr.BytesReclaimed += info.Size()
			return nil
		})
		if !opts.DryRun {
			for i := len(dirsToCheck) - 1; i >= 0; i-- {
				_ = os.Remove(dirsToCheck[i]) // succeeds only if empty
			}
		}
	}

	// --- Step 4: Prune aged terminal (done/dead) rows from jobs.sqlite ---
	if hasJobsDB {
		if store, openErr := jobs.Open(jobsDBPath); openErr == nil {
			if opts.DryRun {
				cutoff := opts.Now.UTC().Add(-opts.JobsMaxAge)
				var cnt int
				_ = store.DB().QueryRowContext(ctx,
					"SELECT COUNT(*) FROM jobs WHERE state IN (?, ?) AND updated_at < ?;",
					string(jobs.StateDone), string(jobs.StateDead), cutoff,
				).Scan(&cnt)
				rr.JobsPruned = cnt
			} else {
				before := dbFamilySize(jobsDBPath)
				if pruned, pErr := store.PruneCompleted(ctx, opts.JobsMaxAge); pErr == nil {
					rr.JobsPruned = pruned
				}
				after := dbFamilySize(jobsDBPath)
				if before > after {
					rr.BytesReclaimed += before - after
				}
			}
			_ = store.Close()
		}
	}

	// --- Step 5: Remove stale probe logs ---
	if !opts.DryRun {
		if n, err := config.CleanProbeLogs(repoDataDir, opts.QueueMaxAge); err == nil {
			rr.ProbeLogsRemoved = n
		}
	}

	return rr
}

func collectCapturedConversationIDs(dataDir, repoID string) map[string]bool {
	captured := make(map[string]bool)
	epStore := episode.NewStore(dataDir, repoID)
	if headers, err := epStore.ListHeaders(); err == nil {
		for _, h := range headers {
			if h == nil {
				continue
			}
			if s := strings.TrimSpace(h.SessionID); s != "" {
				captured[s] = true
			}
			if e := strings.TrimSpace(h.EpisodeID); e != "" {
				captured[e] = true
			}
		}
	}
	// Fallback filename scan in case a header fails to decode or uses a composite name.
	epDir := filepath.Join(dataDir, repoID, "episodes")
	_ = filepath.WalkDir(epDir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, ".jsonl.zst") {
			base := strings.TrimSuffix(name, ".jsonl.zst")
			if base != "" {
				captured[base] = true
			}
		} else if strings.HasSuffix(name, ".json") {
			base := strings.TrimSuffix(name, ".json")
			if base != "" {
				captured[base] = true
			}
		}
		return nil
	})
	return captured
}

func isHexRepoID(name string) bool {
	if len(name) != 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isDigit := c >= '0' && c <= '9'
		isLowerHex := c >= 'a' && c <= 'f'
		if !isDigit && !isLowerHex {
			return false
		}
	}
	return true
}

func inspectOrphanRepoDir(dirPath string) (newest time.Time, totalBytes int64, hasUserDossiers bool) {
	if fi, err := os.Lstat(dirPath); err == nil {
		newest = fi.ModTime()
	}
	userDossiersDir := filepath.Join(dirPath, "user-dossiers")
	_ = filepath.WalkDir(dirPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		if !d.IsDir() {
			totalBytes += info.Size()
			if strings.HasPrefix(path, userDossiersDir+string(os.PathSeparator)) {
				hasUserDossiers = true
			}
		}
		return nil
	})
	return newest, totalBytes, hasUserDossiers
}

func dbFamilySize(dbPath string) int64 {
	var total int64
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if fi, err := os.Stat(dbPath + suffix); err == nil {
			total += fi.Size()
		}
	}
	return total
}

func saveCleanupState(dataDir string, st CleanupState) error {
	path := cleanupStatePath(dataDir)
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dataDir, ".cleanup_state_*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
