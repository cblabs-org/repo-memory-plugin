/*
 * repo-memory-plugin (c) 2026 cblabs-org
 *
 * https://github.com/cblabs-org/repo-memory-plugin
 *
 * SPDX-License-Identifier: Apache-2.0
 *
 * Module: internal/core/tick/spend.go
 * Description: Token spend guard enforcement, quota floor verification, and rolling
 *              token-estimator calibration persistence (Addendum A §6.2–§6.3).
 *
 * Exported Types / Functions:
 * - MaxCalibrationSamples:                  Rolling window size for token estimator calibration.
 * - DefaultQuotaBlockedCooldown:            Cooldown applied after quota/budget exhaustion.
 * - DefaultErrorCooldown:                   Cooldown applied after repeated LLM execution errors.
 * - SpendGuardState:                        Persisted per-job timestamps, cooldowns, and calibration ratios.
 *   - CalibrationMultiplier():              Returns the rolling median calibration multiplier.
 * - EstimateTokensCalibrated():             Estimates token count using calibrated byte-to-token ratio.
 * - SpendGuardsPath():                      Returns the filesystem path to spend_guards.json.
 * - LoadSpendGuardState():                  Reads spend_guards.json from disk.
 * - SaveSpendGuardState():                  Atomically writes spend_guards.json to disk.
 * - PipelineExecutor.CheckSpendInterval():  Evaluates cooldown and min_interval without probing quota.
 * - PipelineExecutor.CheckSpendGuard():     Evaluates whether a background job is allowed under spend guards.
 * - PipelineExecutor.RecordSpendCooldown(): Persists a per-job cooldown until timestamp.
 * - PipelineExecutor.RecordSpendRun():      Records job execution timestamp and token calibration ratio.
 */

package tick

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/cblabs-org/repo-memory-plugin/internal/core/config"
	"github.com/cblabs-org/repo-memory-plugin/internal/core/telemetry"
	"github.com/cblabs-org/repo-memory-plugin/internal/harness"
)

// MaxCalibrationSamples is the rolling window size for token estimator calibration (Addendum A §6.3).
const MaxCalibrationSamples = 10

const (
	// DefaultQuotaBlockedCooldown is the backoff applied when a job is blocked by quota or budget exhaustion.
	DefaultQuotaBlockedCooldown = 15 * time.Minute
	// DefaultErrorCooldown is the backoff applied when a job exits due to repeated LLM execution errors.
	DefaultErrorCooldown = 15 * time.Minute
)

// SpendGuardState persists per-job last-run timestamps, cooldowns, and rolling token calibration ratios
// at <dataDir>/<repoID>/state/spend_guards.json (Addendum A §6.2–§6.3).
type SpendGuardState struct {
	LastRunAt         map[string]string `json:"last_run_at,omitempty"`        // RFC3339 last-run timestamp keyed by job kind.
	CooldownUntil     map[string]string `json:"cooldown_until,omitempty"`     // RFC3339 cooldown expiry keyed by job kind.
	CalibrationRatios []float64         `json:"calibration_ratios,omitempty"` // Rolling actual/estimated token ratios (up to MaxCalibrationSamples).
}

// CalibrationMultiplier returns the rolling median of CalibrationRatios over the last
// MaxCalibrationSamples runs, or 1.0 when no samples have been recorded yet.
func (s SpendGuardState) CalibrationMultiplier() float64 {
	if len(s.CalibrationRatios) == 0 {
		return 1.0
	}
	cp := make([]float64, len(s.CalibrationRatios))
	copy(cp, s.CalibrationRatios)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2.0
}

// EstimateTokensCalibrated estimates the token count of text using len(bytes)/4
// multiplied by the rolling median calibration factor (Addendum A §6.3).
func EstimateTokensCalibrated(text string, st SpendGuardState) int {
	if len(text) == 0 {
		return 0
	}
	base := float64(len(text)) / 4.0
	if base < 1.0 {
		base = 1.0
	}
	est := int(math.Round(base * st.CalibrationMultiplier()))
	if est < 1 {
		est = 1
	}
	return est
}

// SpendGuardsPath returns <dataDir>/<repoID>/state/spend_guards.json.
func SpendGuardsPath(dataDir, repoID string) string {
	return filepath.Join(dataDir, repoID, "state", "spend_guards.json")
}

// LoadSpendGuardState reads <dataDir>/<repoID>/state/spend_guards.json.
// If the file does not exist, an empty SpendGuardState with initialized map is returned without error.
func LoadSpendGuardState(dataDir, repoID string) (SpendGuardState, error) {
	// --- Step 1: Initialize default state and validate paths ---
	st := SpendGuardState{
		LastRunAt:     make(map[string]string),
		CooldownUntil: make(map[string]string),
	}
	if dataDir == "" || repoID == "" {
		return st, nil
	}

	// --- Step 2: Read spend_guards.json from disk ---
	p := SpendGuardsPath(dataDir, repoID)
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return st, fmt.Errorf("reading spend_guards.json: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return st, nil
	}

	// --- Step 3: Unmarshal JSON and ensure state maps are non-nil ---
	if err := json.Unmarshal(data, &st); err != nil {
		return st, fmt.Errorf("parsing spend_guards.json: %w", err)
	}
	if st.LastRunAt == nil {
		st.LastRunAt = make(map[string]string)
	}
	if st.CooldownUntil == nil {
		st.CooldownUntil = make(map[string]string)
	}
	return st, nil
}

// SaveSpendGuardState atomically writes SpendGuardState to <dataDir>/<repoID>/state/spend_guards.json.
func SaveSpendGuardState(dataDir, repoID string, st SpendGuardState) error {
	// --- Step 1: Validate inputs and ensure parent directory exists ---
	if dataDir == "" || repoID == "" {
		return nil
	}
	p := SpendGuardsPath(dataDir, repoID)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return fmt.Errorf("creating state directory: %w", err)
	}
	if st.LastRunAt == nil {
		st.LastRunAt = make(map[string]string)
	}

	// --- Step 2: Serialize state to formatted JSON ---
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling spend_guards.json: %w", err)
	}

	// --- Step 3: Write to a temporary file and atomically rename ---
	tmp := fmt.Sprintf("%s.%d.tmp", p, time.Now().UnixNano())
	if err := os.WriteFile(tmp, append(data, '\n'), 0644); err != nil {
		return fmt.Errorf("writing temp spend_guards.json: %w", err)
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("renaming spend_guards.json: %w", err)
	}
	return nil
}

// effectiveSpendConfig resolves the effective SpendConfig by layering:
// DefaultSpendConfig -> MachineConfig.Spend -> disk RepoConfig.Spend -> in-memory p.cfg.Spend.
func (p *PipelineExecutor) effectiveSpendConfig() config.SpendConfig {
	eff := config.DefaultSpendConfig()
	if p.dataDir != "" {
		if mCfg, err := config.LoadMachineConfig(p.dataDir); err == nil {
			eff = config.MergeSpendConfig(eff, mCfg.Spend)
		}
	}
	if p.repoRoot != "" {
		if rCfg, err := config.LoadRepoConfig(p.repoRoot); err == nil {
			eff = config.MergeSpendConfig(eff, rCfg.Spend)
		}
	}
	eff = config.MergeSpendConfig(eff, p.cfg.Spend)
	return eff
}

// resolvedQuotaGroup returns the configured SpendConfig.QuotaGroup or infers the
// provider quota family ("3p" vs "gemini") from the configured housekeeping model.
func (p *PipelineExecutor) resolvedQuotaGroup(eff config.SpendConfig) string {
	if grp := strings.ToLower(strings.TrimSpace(eff.QuotaGroup)); grp != "" {
		return grp
	}
	model := strings.TrimSpace(os.Getenv("REPO_MEMORY_HOUSEKEEPING_MODEL"))
	if model == "" && p.dataDir != "" {
		if mCfg, err := config.LoadMachineConfig(p.dataDir); err == nil {
			model = strings.TrimSpace(mCfg.HousekeepingModel)
		}
	}
	lowerModel := strings.ToLower(model)
	for _, tok := range []string{"claude", "sonnet", "opus", "haiku", "gpt", "o1-", "o3-", "o4-"} {
		if strings.Contains(lowerModel, tok) {
			return "3p"
		}
	}
	if lowerModel == "o1" || lowerModel == "o3" || lowerModel == "o4" {
		return "3p"
	}
	return "gemini"
}

// selectTargetQuotaBuckets selects quota buckets matching quotaGroup (by group name,
// bucket ID, or bucket name), falling back to all buckets if quotaGroup is "all"/"*"
// or if no bucket matches quotaGroup.
func selectTargetQuotaBuckets(qs *telemetry.QuotaStatus, quotaGroup string) []telemetry.QuotaBucket {
	type scopedBucket struct {
		groupName string
		bucket    telemetry.QuotaBucket
	}

	var all []scopedBucket
	seenID := make(map[string]bool)
	for _, g := range qs.Groups {
		for _, b := range g.Buckets {
			all = append(all, scopedBucket{groupName: g.Name, bucket: b})
			if b.ID != "" {
				seenID[b.ID] = true
			}
		}
	}
	for _, b := range qs.Buckets {
		if b.ID != "" && seenID[b.ID] {
			continue
		}
		all = append(all, scopedBucket{bucket: b})
	}
	if len(all) == 0 {
		return nil
	}

	outAll := make([]telemetry.QuotaBucket, 0, len(all))
	for _, sb := range all {
		outAll = append(outAll, sb.bucket)
	}

	grp := strings.ToLower(strings.TrimSpace(quotaGroup))
	if grp == "" || grp == "all" || grp == "*" {
		return outAll
	}

	matchesGroup := func(sb scopedBucket) bool {
		haystack := strings.ToLower(sb.groupName + " " + sb.bucket.ID + " " + sb.bucket.Name)
		if grp == "3p" {
			return strings.Contains(haystack, "3p") ||
				strings.Contains(haystack, "claude") ||
				strings.Contains(haystack, "gpt")
		}
		return strings.Contains(haystack, grp)
	}

	var matched []telemetry.QuotaBucket
	for _, sb := range all {
		if matchesGroup(sb) {
			matched = append(matched, sb.bucket)
		}
	}
	if len(matched) > 0 {
		return matched
	}
	return outAll
}

// checkQuotaWithFloor reports whether remaining model quota across the target quota group (or all) buckets meets floor.
// The underlying quota probe is memoized on PipelineExecutor for the current run and uses the
// shared disk/memory TTL cache when no custom QuotaChecker is installed.
func (p *PipelineExecutor) checkQuotaWithFloor(ctx context.Context, floor float64) bool {
	// --- Step 1: Resolve floor threshold and return memoized quota if available ---
	if floor <= 0 {
		floor = MinFallbackQuotaFraction
	}

	p.mu.Lock()
	checked := p.quotaChecked
	qs := p.quotaStatus
	err := p.quotaErr
	p.mu.Unlock()

	if !checked {
		if p.QuotaChecker != nil {
			qs, err = p.QuotaChecker(ctx)
		} else {
			qs, err = telemetry.CheckQuotaCached(ctx, p.dataDir, telemetry.DefaultQuotaCacheTTL)
		}
		if ctx == nil || ctx.Err() == nil {
			p.mu.Lock()
			p.quotaChecked = true
			p.quotaStatus = qs
			p.quotaErr = err
			p.mu.Unlock()
		}
	}

	// --- Step 2: Evaluate quota errors and nil status ---
	if err != nil {
		if errors.Is(err, harness.ErrQuotaExhausted) {
			return false
		}
		return true
	}
	if qs == nil {
		return true
	}

	// --- Step 3: Select quota buckets for the configured/inferred model family ---
	targetBuckets := selectTargetQuotaBuckets(qs, p.resolvedQuotaGroup(p.effectiveSpendConfig()))
	if len(targetBuckets) == 0 {
		return true
	}

	// --- Step 4: Verify all target buckets meet the minimum remaining fraction ---
	for _, b := range targetBuckets {
		if b.RemainingFraction < floor {
			return false
		}
	}
	return true
}

// resolveJobSpendConfig returns the effective SpendConfig and JobSpendConfig for jobKind.
func (p *PipelineExecutor) resolveJobSpendConfig(jobKind string) (config.SpendConfig, config.JobSpendConfig) {
	eff := p.effectiveSpendConfig()
	jobCfg, ok := eff.Jobs[jobKind]
	if !ok {
		def := config.DefaultSpendConfig()
		jobCfg = def.Jobs[jobKind]
	}
	return eff, jobCfg
}

// isSpendCooldownActive reports whether jobKind is currently within a persisted cooldown window.
func (p *PipelineExecutor) isSpendCooldownActive(jobKind string) bool {
	if p.dataDir == "" || p.repoID == "" || jobKind == "" {
		return false
	}
	st, err := LoadSpendGuardState(p.dataDir, p.repoID)
	if err != nil {
		return false
	}
	untilStr := strings.TrimSpace(st.CooldownUntil[jobKind])
	if untilStr == "" {
		return false
	}
	untilTime, err := time.Parse(time.RFC3339, untilStr)
	if err != nil {
		return false
	}
	return p.now().Before(untilTime)
}

// CheckSpendInterval evaluates persisted cooldown and min_interval for jobKind without probing quota,
// and returns the effective maxItems batch cap.
func (p *PipelineExecutor) CheckSpendInterval(jobKind string, force bool) (allowed bool, reason string, maxItems int) {
	_, jobCfg := p.resolveJobSpendConfig(jobKind)
	maxItems = jobCfg.MaxItems

	if !force && p.dataDir != "" && p.repoID != "" {
		st, err := LoadSpendGuardState(p.dataDir, p.repoID)
		if err == nil {
			if untilStr := strings.TrimSpace(st.CooldownUntil[jobKind]); untilStr != "" {
				if untilTime, err := time.Parse(time.RFC3339, untilStr); err == nil {
					if p.now().Before(untilTime) {
						return false, "cooldown active", maxItems
					}
				}
			}
			if jobCfg.MinInterval != "" {
				if minDur, err := time.ParseDuration(jobCfg.MinInterval); err == nil && minDur > 0 {
					if lastStr := strings.TrimSpace(st.LastRunAt[jobKind]); lastStr != "" {
						if lastTime, err := time.Parse(time.RFC3339, lastStr); err == nil {
							if p.now().Sub(lastTime) < minDur {
								return false, "min_interval not elapsed", maxItems
							}
						}
					}
				}
			}
		}
	}

	return true, "", maxItems
}

// CheckSpendGuard evaluates whether a background LLM job of jobKind is allowed to run
// under the configured A5 spend guards (cooldown, min_interval, quota_floor) and returns the
// effective maxItems batch cap.
func (p *PipelineExecutor) CheckSpendGuard(jobKind string, force bool) (allowed bool, reason string, maxItems int) {
	allowed, reason, maxItems = p.CheckSpendInterval(jobKind, force)
	if !allowed {
		return false, reason, maxItems
	}

	if !force && p.QuotaChecker != nil {
		eff, _ := p.resolveJobSpendConfig(jobKind)
		if !p.checkQuotaWithFloor(context.Background(), eff.QuotaFloor) {
			return false, "below quota_floor", maxItems
		}
	}

	return true, "", maxItems
}

// RecordSpendCooldown persists a per-job cooldown expiry in spend_guards.json so blocked or
// failing runs do not re-trigger on every subsequent tick.
func (p *PipelineExecutor) RecordSpendCooldown(jobKind string, duration time.Duration) {
	if p.dataDir == "" || p.repoID == "" || jobKind == "" || duration <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	st, err := LoadSpendGuardState(p.dataDir, p.repoID)
	if err != nil {
		st = SpendGuardState{
			LastRunAt:     make(map[string]string),
			CooldownUntil: make(map[string]string),
		}
	}
	if st.CooldownUntil == nil {
		st.CooldownUntil = make(map[string]string)
	}
	st.CooldownUntil[jobKind] = p.now().Add(duration).UTC().Format(time.RFC3339)
	_ = SaveSpendGuardState(p.dataDir, p.repoID, st)
}

// RecordSpendRun updates LastRunAt[jobKind] in spend_guards.json, clears any active cooldown
// for jobKind, and appends actualTokens/estimatedTokens to the rolling 10-sample calibration window
// when both > 0.
func (p *PipelineExecutor) RecordSpendRun(jobKind string, estimatedTokens, actualTokens int) {
	// --- Step 1: Guard against unconfigured paths and acquire executor lock ---
	if p.dataDir == "" || p.repoID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	// --- Step 2: Load existing state, record completion timestamp, and clear cooldown ---
	st, err := LoadSpendGuardState(p.dataDir, p.repoID)
	if err != nil {
		st = SpendGuardState{
			LastRunAt:     make(map[string]string),
			CooldownUntil: make(map[string]string),
		}
	}
	if jobKind != "" {
		st.LastRunAt[jobKind] = p.now().UTC().Format(time.RFC3339)
		if st.CooldownUntil != nil {
			delete(st.CooldownUntil, jobKind)
		}
	}

	// --- Step 3: Append calibration sample and persist bounded window ---
	if estimatedTokens > 0 && actualTokens > 0 {
		ratio := float64(actualTokens) / float64(estimatedTokens)
		st.CalibrationRatios = append(st.CalibrationRatios, ratio)
		if len(st.CalibrationRatios) > MaxCalibrationSamples {
			st.CalibrationRatios = st.CalibrationRatios[len(st.CalibrationRatios)-MaxCalibrationSamples:]
		}
	}
	_ = SaveSpendGuardState(p.dataDir, p.repoID, st)
}
