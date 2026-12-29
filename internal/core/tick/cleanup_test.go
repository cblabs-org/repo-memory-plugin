/*
 * repo-memory-plugin (c) 2026 cblabs-org
 * https://github.com/cblabs-org/repo-memory-plugin
 * SPDX-License-Identifier: Apache-2.0
 */

package tick_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cblabs-org/repo-memory-plugin/internal/core/config"
	"github.com/cblabs-org/repo-memory-plugin/internal/core/episode"
	"github.com/cblabs-org/repo-memory-plugin/internal/core/jobs"
	"github.com/cblabs-org/repo-memory-plugin/internal/core/spool"
	"github.com/cblabs-org/repo-memory-plugin/internal/core/tick"
)

type staticAttributor struct {
	sessions []tick.AttributedSession
}

func (a *staticAttributor) AttributedSessions(_ context.Context, _ map[string]config.RegistryEntry) ([]tick.AttributedSession, error) {
	return a.sessions, nil
}

func TestAsYouGoCaptureAndSweepLifecycle(t *testing.T) {
	dataDir := t.TempDir()
	repoRoot := filepath.Join(t.TempDir(), "repo")
	repoID := "repo-lifecycle"
	convID := "conv-e2e-1"
	_ = os.MkdirAll(filepath.Join(repoRoot, ".memory"), 0o755)
	_ = os.MkdirAll(filepath.Join(dataDir, repoID), 0o755)

	srcDir := filepath.Join(t.TempDir(), "brain", convID)
	_ = os.MkdirAll(srcDir, 0o755)
	srcPath := filepath.Join(srcDir, "transcript.jsonl")
	turn1 := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-10-04T10:00:00Z","content":"turn one"}` + "\n"
	turn2 := `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-10-04T10:01:00Z","content":"turn two"}` + "\n"
	if err := os.WriteFile(srcPath, []byte(turn1), 0o644); err != nil {
		t.Fatal(err)
	}

	enrolled := map[string]config.RegistryEntry{
		repoRoot: {RepoID: repoID, RootPath: repoRoot},
	}
	attr := &staticAttributor{
		sessions: []tick.AttributedSession{{
			ConversationID: convID,
			RepoID:         repoID,
			RepoRoot:       repoRoot,
			TranscriptPath: srcPath,
			Idle:           true,
			Source:         "test",
		}},
	}
	ctx := context.Background()

	// 1. First Sweep stages queue file and enqueues job.
	if err := tick.Sweep(ctx, dataDir, enrolled, attr); err != nil {
		t.Fatalf("sweep 1 failed: %v", err)
	}
	queueFile := filepath.Join(dataDir, repoID, "queue", convID+".jsonl")
	if _, err := os.Stat(queueFile); err != nil {
		t.Fatalf("expected queue file after sweep 1: %v", err)
	}

	// 2. ConvertCapturesToEvidence writes episode, stamps cursor, and deletes queue file.
	jobStore, err := jobs.Open(filepath.Join(dataDir, repoID, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer jobStore.Close()
	epStore := episode.NewStore(dataDir, repoID)
	exec := tick.NewPipelineExecutor(dataDir, repoRoot, repoID, jobStore, epStore)
	if err := exec.ConvertCapturesToEvidence(ctx); err != nil {
		t.Fatalf("convert 1 failed: %v", err)
	}
	if _, err := os.Stat(queueFile); !os.IsNotExist(err) {
		t.Fatalf("expected queue file removed after capture, err=%v", err)
	}
	cursor, err := spool.LoadCopyState(filepath.Join(dataDir, repoID, "state", "cursor_"+convID+".json"))
	if err != nil || cursor == nil || cursor.CapturedOffset != int64(len(turn1)) {
		t.Fatalf("expected cursor CapturedOffset=%d, got %+v err=%v", len(turn1), cursor, err)
	}
	eps1, err := epStore.ListEpisodes()
	if err != nil || len(eps1) != 1 || len(eps1[0].Steps) != 1 {
		t.Fatalf("expected 1 episode with 1 step, got %+v err=%v", eps1, err)
	}

	// 3. Second Sweep with unchanged source MUST skip re-copy and NOT enqueue duplicate job.
	if err := tick.Sweep(ctx, dataDir, enrolled, attr); err != nil {
		t.Fatalf("sweep 2 failed: %v", err)
	}
	if _, err := os.Stat(queueFile); !os.IsNotExist(err) {
		t.Fatalf("expected queue file NOT re-created on sweep 2, err=%v", err)
	}
	list2, _ := jobStore.List(ctx, jobs.Filter{Kind: jobs.KindCapture})
	if len(list2) != 1 {
		t.Fatalf("expected still 1 capture job after sweep 2, got %d", len(list2))
	}

	// 4. Append turn 2 -> third Sweep MUST re-copy full transcript and enqueue a new capture job.
	if err := os.WriteFile(srcPath, []byte(turn1+turn2), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := tick.Sweep(ctx, dataDir, enrolled, attr); err != nil {
		t.Fatalf("sweep 3 failed: %v", err)
	}
	if _, err := os.Stat(queueFile); err != nil {
		t.Fatalf("expected queue file re-created when source grew: %v", err)
	}
	if err := exec.ConvertCapturesToEvidence(ctx); err != nil {
		t.Fatalf("convert 2 failed: %v", err)
	}
	if _, err := os.Stat(queueFile); !os.IsNotExist(err) {
		t.Fatalf("expected queue file removed after capture 2, err=%v", err)
	}
	eps2, err := epStore.ListEpisodes()
	if err != nil || len(eps2) != 1 || len(eps2[0].Steps) != 2 {
		t.Fatalf("expected updated episode with 2 steps, got %d eps err=%v", len(eps2), err)
	}
}

func TestConvertCapturesToEvidence_PreservesQueueOnConcurrentGrowth(t *testing.T) {
	dataDir := t.TempDir()
	repoRoot := filepath.Join(t.TempDir(), "repo")
	repoID := "repo-race"
	convID := "conv-race-1"
	queueDir := filepath.Join(dataDir, repoID, "queue")
	stateDir := filepath.Join(dataDir, repoID, "state")
	_ = os.MkdirAll(queueDir, 0o755)
	_ = os.MkdirAll(stateDir, 0o755)

	content := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-10-04T10:00:00Z","content":"hello"}` + "\n"
	queuePath := filepath.Join(queueDir, convID+".jsonl")
	_ = os.WriteFile(queuePath, []byte(content), 0o644)

	// Cursor ByteOffset intentionally behind queue file size (simulates concurrent append).
	_ = spool.SaveCopyState(filepath.Join(stateDir, "cursor_"+convID+".json"), &spool.CopyState{
		ConversationID: convID,
		ByteOffset:     int64(len(content) - 10),
		PrefixHash:     "stale",
		CopiedAt:       time.Now().UTC(),
	})

	store, err := jobs.Open(filepath.Join(dataDir, repoID, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	payload, _ := json.Marshal(spool.Entry{
		Kind:           spool.KindCapture,
		ConversationID: convID,
		TranscriptPath: queuePath,
		RepoRoot:       repoRoot,
	})
	_, _ = store.Enqueue(context.Background(), &jobs.Job{
		Kind:           jobs.KindCapture,
		IdempotencyKey: "race-1",
		Payload:        string(payload),
	})

	exec := tick.NewPipelineExecutor(dataDir, repoRoot, repoID, store, episode.NewStore(dataDir, repoID))
	if err := exec.ConvertCapturesToEvidence(context.Background()); err != nil {
		t.Fatalf("ConvertCapturesToEvidence failed: %v", err)
	}
	if _, err := os.Stat(queuePath); err != nil {
		t.Fatalf("expected queue file preserved when cursor lags file size, err=%v", err)
	}
}

func TestRunCleanup_SafetyBoundaries(t *testing.T) {
	dataDir := t.TempDir()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-40 * 24 * time.Hour)
	midTime := now.Add(-2 * time.Hour)
	freshTime := now.Add(-2 * time.Minute)

	repoRoot := filepath.Join(t.TempDir(), "enrolled-repo")
	_ = os.MkdirAll(filepath.Join(repoRoot, ".memory"), 0o755)
	repoID := strings.Repeat("a", 64)
	repoDataDir := filepath.Join(dataDir, repoID)
	for _, sub := range []string{"queue", "state", "episodes", "evidence/notes", "user-dossiers", "ledgers", "quarantine", "raw/claude-code"} {
		_ = os.MkdirAll(filepath.Join(repoDataDir, sub), 0o755)
	}
	_ = config.AddToRegistry(dataDir, []string{repoRoot}, repoID, repoRoot)

	// Protected files that MUST remain untouched.
	protected := []string{
		filepath.Join(repoDataDir, "evidence", "notes", "note-1.json"),
		filepath.Join(repoDataDir, "user-dossiers", "u.md"),
		filepath.Join(repoDataDir, "ledgers", "conv.json"),
		filepath.Join(repoDataDir, "quarantine", "q.json"),
		filepath.Join(repoDataDir, "index.db"),
		filepath.Join(dataDir, "backups", "b.tar"),
	}
	for _, p := range protected {
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte("keep"), 0o644)
	}

	// Write one captured episode for conv-captured.
	epStore := episode.NewStore(dataDir, repoID)
	ep := episode.NewEpisode(episode.Header{
		EpisodeID: "ep-cap",
		SessionID: "conv-captured",
		RepoID:    repoID,
		Harness:   "antigravity",
		Started:   oldTime,
		Ended:     oldTime,
	})
	if _, err := epStore.WriteEpisode(ep); err != nil {
		t.Fatal(err)
	}

	// Write queue files: captured (old -> DELETE), uncaptured (old -> KEEP), active-job (old+captured -> KEEP), recent (fresh+captured -> KEEP).
	writeQueue := func(convID, body string, mt time.Time) string {
		p := filepath.Join(repoDataDir, "queue", convID+".jsonl")
		_ = os.WriteFile(p, []byte(body), 0o644)
		_ = os.Chtimes(p, mt, mt)
		return p
	}
	srcBody := `{"step":0}` + "\n"
	srcFile := filepath.Join(t.TempDir(), "src.jsonl")
	_ = os.WriteFile(srcFile, []byte(srcBody), 0o644)
	qCaptured := writeQueue("conv-captured", srcBody, midTime)
	resCopy, _ := spool.CopyFileIncremental(srcFile, qCaptured, filepath.Join(repoDataDir, "state", "cursor_conv-captured.json"), "conv-captured")
	_ = os.Chtimes(qCaptured, midTime, midTime)
	_ = resCopy

	qUncaptured := writeQueue("conv-uncaptured", srcBody, midTime)
	qActive := writeQueue("conv-active", srcBody, midTime)
	qFresh := writeQueue("conv-fresh", srcBody, freshTime)
	_, _ = epStore.WriteEpisode(episode.NewEpisode(episode.Header{EpisodeID: "ep-act", SessionID: "conv-active", RepoID: repoID, Harness: "antigravity", Started: oldTime, Ended: oldTime}))
	_, _ = epStore.WriteEpisode(episode.NewEpisode(episode.Header{EpisodeID: "ep-fr", SessionID: "conv-fresh", RepoID: repoID, Harness: "antigravity", Started: freshTime, Ended: freshTime}))

	// Jobs: active capture job for conv-active + old done job + recent done job.
	store, err := jobs.Open(filepath.Join(repoDataDir, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	jActive, _ := store.Enqueue(context.Background(), &jobs.Job{Kind: jobs.KindCapture, IdempotencyKey: "act", Payload: `{"conversation_id":"conv-active"}`})
	jOldDone, _ := store.Enqueue(context.Background(), &jobs.Job{Kind: jobs.KindCapture, IdempotencyKey: "old-done", Payload: `{"conversation_id":"conv-captured"}`})
	_, _ = store.DB().Exec("UPDATE jobs SET state = 'done', updated_at = ? WHERE id = ?", oldTime, jOldDone.ID)
	_ = store.Close()

	// Raw Claude Code mirrors: old -> DELETE, fresh -> KEEP.
	oldRaw := filepath.Join(repoDataDir, "raw", "claude-code", "sub", "old.jsonl")
	newRaw := filepath.Join(repoDataDir, "raw", "claude-code", "new.jsonl")
	_ = os.MkdirAll(filepath.Dir(oldRaw), 0o755)
	_ = os.WriteFile(oldRaw, []byte("{}\n"), 0o644)
	_ = os.Chtimes(oldRaw, oldTime, oldTime)
	_ = os.WriteFile(newRaw, []byte("{}\n"), 0o644)
	_ = os.Chtimes(newRaw, freshTime, freshTime)

	// Orphan 64-hex dirs: old empty -> DELETE, recent -> KEEP, with user-dossiers -> KEEP.
	orphanOld := filepath.Join(dataDir, strings.Repeat("b", 64))
	orphanRecent := filepath.Join(dataDir, strings.Repeat("c", 64))
	orphanUser := filepath.Join(dataDir, strings.Repeat("d", 64))
	_ = os.MkdirAll(filepath.Join(orphanOld, "episodes"), 0o755)
	fOld := filepath.Join(orphanOld, "episodes", "e.zst")
	_ = os.WriteFile(fOld, []byte("old"), 0o644)
	_ = os.Chtimes(fOld, oldTime, oldTime)
	_ = os.Chtimes(filepath.Join(orphanOld, "episodes"), oldTime, oldTime)
	_ = os.Chtimes(orphanOld, oldTime, oldTime)

	_ = os.MkdirAll(orphanRecent, 0o755)
	fRec := filepath.Join(orphanRecent, "recent.txt")
	_ = os.WriteFile(fRec, []byte("new"), 0o644)
	_ = os.Chtimes(fRec, freshTime, freshTime)

	_ = os.MkdirAll(filepath.Join(orphanUser, "user-dossiers"), 0o755)
	fUser := filepath.Join(orphanUser, "user-dossiers", "personal.md")
	_ = os.WriteFile(fUser, []byte("keep"), 0o644)
	_ = os.Chtimes(fUser, oldTime, oldTime)
	_ = os.Chtimes(filepath.Join(orphanUser, "user-dossiers"), oldTime, oldTime)
	_ = os.Chtimes(orphanUser, oldTime, oldTime)

	// 1. Dry-run must NOT mutate anything.
	dry, err := tick.RunCleanup(context.Background(), dataDir, tick.CleanupOptions{Now: now, DryRun: true})
	if err != nil {
		t.Fatalf("dry-run RunCleanup failed: %v", err)
	}
	if len(dry.Repos) != 1 || dry.Repos[0].QueueFilesRemoved != 1 || dry.Repos[0].QueueFilesSkippedUncaptured != 1 || dry.Repos[0].QueueFilesSkippedActive != 2 || dry.Repos[0].RawFilesRemoved != 1 || dry.Repos[0].JobsPruned != 1 {
		t.Fatalf("unexpected dry-run repo report: %+v", dry.Repos)
	}
	if dry.OrphanDirsRemoved != 1 || dry.OrphanDirsSkipped != 2 {
		t.Fatalf("unexpected dry-run orphan counts: removed=%d skipped=%d", dry.OrphanDirsRemoved, dry.OrphanDirsSkipped)
	}
	if _, err := os.Stat(qCaptured); err != nil {
		t.Fatalf("dry-run must not delete %s", qCaptured)
	}
	if _, err := os.Stat(orphanOld); err != nil {
		t.Fatalf("dry-run must not delete %s", orphanOld)
	}

	// 2. Real run.
	rep, err := tick.RunCleanup(context.Background(), dataDir, tick.CleanupOptions{Now: now})
	if err != nil {
		t.Fatalf("RunCleanup failed: %v", err)
	}
	if rep.OrphanDirsRemoved != 1 || rep.OrphanDirsSkipped != 2 {
		t.Fatalf("unexpected real orphan counts: removed=%d skipped=%d", rep.OrphanDirsRemoved, rep.OrphanDirsSkipped)
	}

	// Verify deletions.
	for _, gone := range []string{qCaptured, oldRaw, orphanOld} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("expected %s to be deleted, err=%v", gone, err)
		}
	}
	// Verify cursor for conv-captured was stamped so future Sweep won't re-copy!
	cur, err := spool.LoadCopyState(filepath.Join(repoDataDir, "state", "cursor_conv-captured.json"))
	if err != nil || cur == nil || cur.CapturedOffset != int64(len(srcBody)) {
		t.Fatalf("expected captured cursor stamped on cleanup, got %+v err=%v", cur, err)
	}

	// Verify preservations.
	for _, keep := range append(protected, qUncaptured, qActive, qFresh, newRaw, orphanRecent, orphanUser) {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("expected %s to be preserved, err=%v", keep, err)
		}
	}
	// Verify active job still exists and old done job deleted.
	store, err = jobs.Open(filepath.Join(repoDataDir, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.Get(context.Background(), jActive.ID); err != nil {
		t.Errorf("expected active job preserved, err=%v", err)
	}
	if _, err := store.Get(context.Background(), jOldDone.ID); err != jobs.ErrJobNotFound {
		t.Errorf("expected old done job deleted, err=%v", err)
	}
}

func TestRunCleanup_EmptyRegistrySkipsOrphanDeletion(t *testing.T) {
	dataDir := t.TempDir()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-30 * 24 * time.Hour)

	hexDir := filepath.Join(dataDir, strings.Repeat("e", 64))
	_ = os.MkdirAll(hexDir, 0o755)
	_ = os.Chtimes(hexDir, oldTime, oldTime)

	// Missing registry.json -> MUST NOT delete hex dir.
	if _, err := tick.RunCleanup(context.Background(), dataDir, tick.CleanupOptions{Now: now}); err != nil {
		t.Fatalf("RunCleanup failed: %v", err)
	}
	if _, err := os.Stat(hexDir); err != nil {
		t.Fatalf("expected hex dir preserved when registry missing, err=%v", err)
	}

	// Empty registry.json -> MUST NOT delete hex dir.
	_ = os.WriteFile(filepath.Join(dataDir, "registry.json"), []byte("{}"), 0o644)
	if _, err := tick.RunCleanup(context.Background(), dataDir, tick.CleanupOptions{Now: now}); err != nil {
		t.Fatalf("RunCleanup failed: %v", err)
	}
	if _, err := os.Stat(hexDir); err != nil {
		t.Fatalf("expected hex dir preserved when registry empty, err=%v", err)
	}
}

func TestRunPeriodicCleanupIfDue(t *testing.T) {
	dataDir := t.TempDir()
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	_, ran1, err := tick.RunPeriodicCleanupIfDue(context.Background(), dataDir, time.Hour, tick.CleanupOptions{Now: t0})
	if err != nil || !ran1 {
		t.Fatalf("expected first periodic cleanup to run, ran=%v err=%v", ran1, err)
	}

	_, ran2, err := tick.RunPeriodicCleanupIfDue(context.Background(), dataDir, time.Hour, tick.CleanupOptions{Now: t0.Add(20 * time.Minute)})
	if err != nil || ran2 {
		t.Fatalf("expected second periodic cleanup skipped within interval, ran=%v err=%v", ran2, err)
	}

	_, ran3, err := tick.RunPeriodicCleanupIfDue(context.Background(), dataDir, time.Hour, tick.CleanupOptions{Now: t0.Add(61 * time.Minute)})
	if err != nil || !ran3 {
		t.Fatalf("expected third periodic cleanup to run after interval, ran=%v err=%v", ran3, err)
	}
}
