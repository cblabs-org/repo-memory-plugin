/*
 * repo-memory-plugin (c) 2026 cblabs-org
 *
 * https://github.com/cblabs-org/repo-memory-plugin
 *
 * SPDX-License-Identifier: Apache-2.0
 *
 * Module: cmd/repo-memory/cmd_cleanup.go
 * Description: Implements the `repo-memory cleanup` (alias `prune`) CLI command
 *              for pruning ephemeral local state under the machine data directory.
 *
 * Exported Types / Functions:
 * - (none — package main CLI command registration)
 */

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/cblabs-org/repo-memory-plugin/internal/core/config"
	"github.com/cblabs-org/repo-memory-plugin/internal/core/telemetry"
	"github.com/cblabs-org/repo-memory-plugin/internal/core/tick"
	"github.com/spf13/cobra"
)

var (
	cleanupDryRun       bool
	cleanupJSON         bool
	cleanupDataDir      string
	cleanupAgyMaxAge    time.Duration
	cleanupQueueMaxAge  time.Duration
	cleanupJobsMaxAge   time.Duration
	cleanupRawMaxAge    time.Duration
	cleanupOrphanMaxAge time.Duration
)

// cleanupCmd defines the `repo-memory cleanup` subcommand.
var cleanupCmd = &cobra.Command{
	Use:     "cleanup",
	Aliases: []string{"prune"},
	Short:   "Prune ephemeral local state (agy-home sessions, captured queue files, old jobs, orphan dirs)",
	RunE: func(cmd *cobra.Command, args []string) error {
		dataDir := cleanupDataDir
		if dataDir == "" {
			dataDir = config.DataDir()
		}

		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}

		// Acquire tick.lock with brief retry when mutating disk so we don't collide with scheduled ticks.
		if !cleanupDryRun {
			if err := os.MkdirAll(dataDir, 0o755); err != nil {
				return err
			}
			lockPath := filepath.Join(dataDir, "tick.lock")
			var lock *tick.Lock
			deadline := time.Now().Add(15 * time.Second)
			for {
				var err error
				lock, err = tick.TryLock(lockPath)
				if err == nil {
					break
				}
				if !errors.Is(err, tick.ErrLocked) {
					return fmt.Errorf("acquiring tick lock: %w", err)
				}
				if time.Now().After(deadline) {
					return fmt.Errorf("timed out waiting for active repo-memory tick to finish")
				}
				time.Sleep(250 * time.Millisecond)
			}
			defer lock.Unlock()
		}

		opts := tick.CleanupOptions{
			AgyMaxAge:    cleanupAgyMaxAge,
			QueueMaxAge:  cleanupQueueMaxAge,
			JobsMaxAge:   cleanupJobsMaxAge,
			RawMaxAge:    cleanupRawMaxAge,
			OrphanMaxAge: cleanupOrphanMaxAge,
			DryRun:       cleanupDryRun,
		}

		report, err := tick.RunCleanup(ctx, dataDir, opts)
		if err != nil {
			return err
		}

		out := cmd.OutOrStdout()
		if cleanupJSON {
			enc := json.NewEncoder(out)
			enc.SetIndent("", "  ")
			return enc.Encode(report)
		}

		prefix := ""
		if report.DryRun {
			prefix = "[dry-run] "
		}
		fmt.Fprintf(out, "%sCleanup summary for %s\n", prefix, dataDir)
		fmt.Fprintf(out, "  agy-home:    %d conversations removed (%d active skipped), %d files, %d summary rows, %s reclaimed\n",
			report.AgyHome.ConversationsRemoved,
			report.AgyHome.ConversationsSkippedActive,
			report.AgyHome.FilesRemoved,
			report.AgyHome.SummaryRowsPruned,
			formatBytes(report.AgyHome.BytesReclaimed),
		)
		for _, rr := range report.Repos {
			fmt.Fprintf(out, "  repo %s (%s): queue=%d removed (%d uncaptured, %d active skipped), raw=%d, jobs=%d, probes=%d, %s\n",
				rr.RepoID[:min(12, len(rr.RepoID))],
				filepath.Base(rr.RootPath),
				rr.QueueFilesRemoved,
				rr.QueueFilesSkippedUncaptured,
				rr.QueueFilesSkippedActive,
				rr.RawFilesRemoved,
				rr.JobsPruned,
				rr.ProbeLogsRemoved,
				formatBytes(rr.BytesReclaimed),
			)
		}
		fmt.Fprintf(out, "  orphan dirs: %d removed (%d skipped)\n", report.OrphanDirsRemoved, report.OrphanDirsSkipped)
		fmt.Fprintf(out, "  total reclaimed: %s\n", formatBytes(report.TotalBytesReclaimed))
		for _, w := range report.Warnings {
			fmt.Fprintf(out, "  warning: %s\n", w)
		}
		return nil
	},
}

func formatBytes(b int64) string {
	const (
		KB = 1024.0
		MB = 1024.0 * KB
		GB = 1024.0 * MB
	)
	fb := float64(b)
	switch {
	case fb >= GB:
		return fmt.Sprintf("%.2f GB", fb/GB)
	case fb >= MB:
		return fmt.Sprintf("%.2f MB", fb/MB)
	case fb >= KB:
		return fmt.Sprintf("%.1f KB", fb/KB)
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func init() {
	cleanupCmd.Flags().BoolVar(&cleanupDryRun, "dry-run", false, "Preview what would be removed without modifying disk or databases")
	cleanupCmd.Flags().BoolVar(&cleanupJSON, "json", false, "Emit structured JSON report")
	cleanupCmd.Flags().StringVar(&cleanupDataDir, "data-dir", "", "Override repo-memory data directory")
	cleanupCmd.Flags().DurationVar(&cleanupAgyMaxAge, "agy-max-age", telemetry.DefaultAgySessionMaxAge, "Minimum age before pruning agy-home sessions")
	cleanupCmd.Flags().DurationVar(&cleanupQueueMaxAge, "queue-max-age", tick.DefaultQueueCleanupGraceAge, "Minimum age before pruning captured queue files")
	cleanupCmd.Flags().DurationVar(&cleanupJobsMaxAge, "jobs-max-age", tick.DefaultJobsRetentionAge, "Minimum age before pruning done/dead job rows")
	cleanupCmd.Flags().DurationVar(&cleanupRawMaxAge, "raw-max-age", tick.DefaultRawRetentionAge, "Minimum age before pruning raw/claude-code transcript mirrors")
	cleanupCmd.Flags().DurationVar(&cleanupOrphanMaxAge, "orphan-max-age", tick.DefaultOrphanRepoMaxAge, "Minimum age before pruning unregistered 64-char hex repo dirs")
}
